# API Reference

## Packages
- [sonic.k8c.io/v1alpha1](#sonick8ciov1alpha1)


## sonic.k8c.io/v1alpha1

Package v1alpha1 contains API Schema definitions for the settings.gardener.cloud API group

Package v1alpha1 contains API Schema definitions for the networking v1alpha1 API group.

SPDX-License-Identifier: Apache-2.0

SPDX-License-Identifier: Apache-2.0

SPDX-License-Identifier: Apache-2.0

### Resource Types
- [External](#external)
- [Fabric](#fabric)
- [Subnet](#subnet)
- [Switch](#switch)
- [SwitchACLBinding](#switchaclbinding)
- [SwitchACLPolicy](#switchaclpolicy)
- [SwitchArtifact](#switchartifact)
- [SwitchArtifactRollout](#switchartifactrollout)
- [SwitchBGP](#switchbgp)
- [SwitchBGPPeer](#switchbgppeer)
- [SwitchBufferPG](#switchbufferpg)
- [SwitchBufferPool](#switchbufferpool)
- [SwitchBufferProfile](#switchbufferprofile)
- [SwitchBufferQueue](#switchbufferqueue)
- [SwitchCommand](#switchcommand)
- [SwitchConfig](#switchconfig)
- [SwitchCredentials](#switchcredentials)
- [SwitchDHCPRelay](#switchdhcprelay)
- [SwitchEVPN](#switchevpn)
- [SwitchEVPNPeer](#switchevpnpeer)
- [SwitchFRRMigration](#switchfrrmigration)
- [SwitchInterface](#switchinterface)
- [SwitchL3Interface](#switchl3interface)
- [SwitchMLAG](#switchmlag)
- [SwitchManagement](#switchmanagement)
- [SwitchPortBreakout](#switchportbreakout)
- [SwitchPortChannel](#switchportchannel)
- [SwitchQoSBinding](#switchqosbinding)
- [SwitchQoSMap](#switchqosmap)
- [SwitchScheduler](#switchscheduler)
- [SwitchStaticRoute](#switchstaticroute)
- [SwitchSystem](#switchsystem)
- [SwitchVLAN](#switchvlan)
- [SwitchVLANVNI](#switchvlanvni)
- [SwitchVRF](#switchvrf)
- [SwitchVXLANTunnel](#switchvxlantunnel)
- [VPC](#vpc)
- [VPCPeering](#vpcpeering)



#### ACLAction

_Underlying type:_ _string_



_Validation:_
- Enum: [Permit Drop]

_Appears in:_
- [ACLRule](#aclrule)
- [SwitchACLPolicySpec](#switchaclpolicyspec)
- [SwitchConfigACLTable](#switchconfigacltable)



#### ACLRule



ACLRule matches one IP family. Ports require an explicit TCP or UDP protocol.



_Appears in:_
- [SwitchACLPolicySpec](#switchaclpolicyspec)
- [SwitchConfigACLTable](#switchconfigacltable)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _[TrafficPolicyName](#trafficpolicyname)_ |  |  | MaxLength: 64 <br />Pattern: `^[A-Za-z][A-Za-z0-9_-]\{0,63\}$` <br /> |
| `priority` _integer_ |  |  | Maximum: 999999 <br />Minimum: 2 <br /> |
| `action` _[ACLAction](#aclaction)_ |  |  | Enum: [Permit Drop] <br /> |
| `source` _[NetworkPrefix](#networkprefix)_ |  |  | MaxLength: 49 <br /> |
| `destination` _[NetworkPrefix](#networkprefix)_ |  |  | MaxLength: 49 <br /> |
| `protocol` _integer_ |  |  | Maximum: 143 <br />Minimum: 1 <br /> |
| `sourcePort` _integer_ |  |  | Maximum: 65535 <br />Minimum: 0 <br /> |
| `destinationPort` _integer_ |  |  | Maximum: 65535 <br />Minimum: 0 <br /> |


#### AdminState

_Underlying type:_ _string_





_Appears in:_
- [SwitchBGPPeerSpec](#switchbgppeerspec)
- [SwitchConfigBGPPeer](#switchconfigbgppeer)
- [SwitchConfigBreakout](#switchconfigbreakout)
- [SwitchConfigEVPNPeer](#switchconfigevpnpeer)
- [SwitchConfigPort](#switchconfigport)
- [SwitchConfigPortChannel](#switchconfigportchannel)
- [SwitchConfigVXLAN](#switchconfigvxlan)
- [SwitchEVPNPeerSpec](#switchevpnpeerspec)
- [SwitchEVPNSpec](#switchevpnspec)
- [SwitchInterfaceSpec](#switchinterfacespec)
- [SwitchInterfaceStatus](#switchinterfacestatus)
- [SwitchPortBreakoutChild](#switchportbreakoutchild)
- [SwitchPortBreakoutSpec](#switchportbreakoutspec)
- [SwitchPortChannelSpec](#switchportchannelspec)

| Field | Description |
| --- | --- |
| `Unknown` |  |
| `Up` |  |
| `Down` |  |


#### ArtifactAgentOptions



ArtifactAgentOptions is rendered into a fixed unit; unit text and arbitrary
flags cannot be supplied as artifact content.



_Appears in:_
- [SwitchArtifactSpec](#switchartifactspec)
- [SwitchArtifactTemplateSpec](#switchartifacttemplatespec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `hostConfig` _boolean_ |  |  |  |
| `hostGuard` _boolean_ |  |  |  |
| `bindAddress` _string_ |  |  |  |
| `port` _integer_ |  |  | Maximum: 65535 <br />Minimum: 1 <br /> |
| `readOnly` _boolean_ |  |  |  |
| `vlanAuthority` _boolean_ |  |  |  |
| `breakout` _boolean_ |  |  |  |
| `network` _boolean_ |  |  |  |
| `frrMigration` _boolean_ |  |  |  |
| `trafficPolicy` _boolean_ |  |  |  |
| `redundancy` _boolean_ |  |  |  |
| `artifacts` _boolean_ |  |  |  |
| `switchConfigTransactions` _boolean_ | SwitchConfigTransactions runs the agent with its transaction engine<br />(--switchconfig-transactions): every SwitchConfig generation is<br />snapshotted, journaled, applied, verified and kept only when confirmed,<br />otherwise rolled back. The journal is the fixed directory<br />/host/sonic-operator-transaction-journal. Requires network, hostGuard<br />and bootstrap.hostRecovery with journalLayout FleetHostV2, whose<br />rollback watchdog watches the journal and whose bootstrap creates it. |  |  |
| `switchConfigOwnership` _boolean_ | SwitchConfigOwnership keeps the claims of the last applied generation<br />in the fixed file<br />/host/sonic-operator-switchconfig-ownership/ownership.json<br />(--switchconfig-ownership-file), so that the agent deletes what a<br />generation drops. Unset: the agent never deletes. Requires<br />switchConfigTransactions. |  |  |
| `sonicContainerAccess` _boolean_ | SONiCContainerAccess gives the agent the switch's Docker Engine API<br />socket /var/run/docker.sock (--sonic-container-socket) for the checks<br />that run inside a SONiC container. Access to the socket is root on<br />the switch. |  |  |
| `writeCeiling` _[ArtifactWriteCeilingGroup](#artifactwriteceilinggroup) array_ | WriteCeiling is rendered as --write-ceiling. The unit keeps the flags<br />of the options above, and the agent permits only the groups both<br />allow, so it can only narrow them. It may list only groups the other<br />options permit. |  | Enum: [base network traffic-policy redundancy frr-migration authoritative-vlans breakout host artifacts] <br />MaxItems: 9 <br />MinItems: 1 <br /> |


#### ArtifactBootstrapSpec



ArtifactBootstrapSpec declares the immutable recovery baseline. The main
agent independently enforces it so recovery never depends on replacing itself.
Changes are governed by SwitchArtifactSpec.BootstrapMigrationFrom.



_Appears in:_
- [SwitchArtifactSpec](#switchartifactspec)
- [SwitchArtifactTemplateSpec](#switchartifacttemplatespec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `hostRecovery` _[ArtifactHostRecoverySpec](#artifacthostrecoveryspec)_ |  |  |  |
| `supervisorSHA256` _string_ |  |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `supervisorChunks` _[ArtifactContentRef](#artifactcontentref) array_ |  |  | MaxItems: 256 <br />MinItems: 1 <br /> |
| `policySHA256` _string_ |  |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `policyRef` _[ArtifactContentRef](#artifactcontentref)_ |  |  |  |
| `unitSHA256` _string_ | SHA of the fixed unit generated by the agent protocol version. |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |


#### ArtifactContentRef



ArtifactContentRef pins an immutable object, including its UID, so deleting
and recreating an identically named source cannot replace approved bytes.



_Appears in:_
- [ArtifactBootstrapSpec](#artifactbootstrapspec)
- [ArtifactFile](#artifactfile)
- [ArtifactHostRecoverySpec](#artifacthostrecoveryspec)
- [ArtifactMACHookSpec](#artifactmachookspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `kind` _string_ |  |  | Enum: [ConfigMap Secret] <br /> |
| `name` _string_ |  |  | MinLength: 1 <br /> |
| `uid` _string_ |  |  | MinLength: 1 <br /> |
| `key` _string_ |  |  | MinLength: 1 <br /> |


#### ArtifactFile







_Appears in:_
- [SwitchArtifactSpec](#switchartifactspec)
- [SwitchArtifactTemplateSpec](#switchartifacttemplatespec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `slot` _string_ |  |  | Enum: [AgentBinary AgentCertificate AgentKey AgentCA PlatformJSON HWSKUJSON PortConfig SAIProfile BroadcomConfig PlatformWheel PlatformInit PlatformChassis PlatformSFP PlatformEEPROM PlatformPSU PlatformFan PlatformThermal PlatformAPI PlatformComponent PlatformFanDrawer] <br /> |
| `sha256` _string_ | SHA256 is over the concatenation of the referenced chunks in order. |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `chunks` _[ArtifactContentRef](#artifactcontentref) array_ | Chunks permit binaries larger than the Kubernetes single-object limit. |  | MaxItems: 256 <br />MinItems: 1 <br /> |


#### ArtifactHostRecoverySpec



ArtifactHostRecoverySpec selects the finite FleetHostV1 or FleetHostV2 suite.
No executable arguments, destination paths or generated unit text are
accepted.



_Appears in:_
- [ArtifactBootstrapSpec](#artifactbootstrapspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `binarySHA256` _string_ |  |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `binaryChunks` _[ArtifactContentRef](#artifactcontentref) array_ |  |  | MaxItems: 256 <br />MinItems: 1 <br /> |
| `profileSHA256` _string_ |  |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `profileRef` _[ArtifactContentRef](#artifactcontentref)_ |  |  |  |
| `serviceSHA256` _string_ |  |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `timerSHA256` _string_ |  |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `configSHA256` _string_ |  |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `journalLayout` _string_ | JournalLayout is the fixed journal layout of the recovery<br />configuration. FleetHostV2 adds the SwitchConfig transaction journal<br />/host/sonic-operator-transaction-journal, so that the watchdog is also<br />the independent rollback watchdog the agent requires for SwitchConfig<br />transactions; FleetHostV1 has none. A switch keeps the layout it was<br />bootstrapped with. |  | Enum: [FleetHostV1 FleetHostV2] <br /> |
| `macHooks` _[ArtifactMACHookSpec](#artifactmachookspec) array_ |  |  | MaxItems: 2 <br /> |


#### ArtifactMACHookSpec







_Appears in:_
- [ArtifactHostRecoverySpec](#artifacthostrecoveryspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `kind` _string_ | dc-management-only and set-management are deprecated legacy names for the<br />same helpers, accepted for hooks installed by earlier releases. |  | Enum: [management-mac-python management-mac-shell dc-management-only set-management] <br /> |
| `sourceHookSHA256` _string_ |  |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `sourceHookRef` _[ArtifactContentRef](#artifactcontentref)_ |  |  |  |
| `helperSHA256` _string_ |  |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `helperRef` _[ArtifactContentRef](#artifactcontentref)_ |  |  |  |


#### ArtifactWriteCeilingGroup

_Underlying type:_ _string_

ArtifactWriteCeilingGroup is a table group of the agent's write ceiling.
reboot is not offered: the deprecated flags of the generated unit never
permit it, so the agent would drop it.

_Validation:_
- Enum: [base network traffic-policy redundancy frr-migration authoritative-vlans breakout host artifacts]

_Appears in:_
- [ArtifactAgentOptions](#artifactagentoptions)



#### BreakoutManagementPolicy

_Underlying type:_ _string_

BreakoutManagementPolicy controls whether a port layout may be changed.

_Validation:_
- Enum: [Observe Manage]

_Appears in:_
- [SwitchPortBreakoutSpec](#switchportbreakoutspec)

| Field | Description |
| --- | --- |
| `Observe` |  |
| `Manage` |  |


#### BufferName

_Underlying type:_ _string_

BufferName is a literal native buffer name, not a Kubernetes object reference.

_Validation:_
- MaxLength: 32
- Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]{0,31}$`

_Appears in:_
- [SwitchBufferPGSpec](#switchbufferpgspec)
- [SwitchBufferPoolSpec](#switchbufferpoolspec)
- [SwitchBufferProfileSpec](#switchbufferprofilespec)
- [SwitchBufferQueueSpec](#switchbufferqueuespec)
- [SwitchConfigBufferPool](#switchconfigbufferpool)
- [SwitchConfigBufferProfile](#switchconfigbufferprofile)
- [SwitchConfigPriorityGroupBuffer](#switchconfigprioritygroupbuffer)
- [SwitchConfigQueueBuffer](#switchconfigqueuebuffer)



#### ConfigDelivery

_Underlying type:_ _string_

ConfigDelivery selects how a switch receives its configuration.



_Appears in:_
- [SwitchSpec](#switchspec)

| Field | Description |
| --- | --- |
| `Push` | ConfigDeliveryPush: the manager dials the switch's agent.<br /> |
| `Switchlet` | ConfigDeliverySwitchlet: the switch's agent watches its own<br />SwitchConfig in kube-apiserver; the manager never dials the switch.<br /> |


#### Container



Container declares a Docker container that the provisioning server starts on
the switch during generated ZTP provisioning.



_Appears in:_
- [SwitchSpec](#switchspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | Name is both the Docker container name and its stable identity on the switch. |  | MaxLength: 63 <br />Pattern: `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` <br /> |
| `image` _string_ | Image is the container image pulled by Docker on the switch. |  | MinLength: 1 <br /> |
| `command` _string array_ | Command overrides the image entrypoint. |  |  |
| `args` _string array_ | Args are appended after Command, or after the image entrypoint when Command is empty. |  |  |
| `volumeMounts` _[VolumeMount](#volumemount) array_ | VolumeMounts describes the volumes mounted into the container. Each mount<br />name must refer to an entry in SwitchSpec.Volumes. |  |  |
| `hostPID` _boolean_ | HostPID controls whether the container shares the SONiC host PID namespace. |  |  |
| `securityContext` _[ContainerSecurityContext](#containersecuritycontext)_ | SecurityContext configures the Unix identity used to run the container. |  |  |
| `injectControlKubeconfig` _boolean_ | InjectControlKubeconfig mounts the operator's configured control kubeconfig<br />into this container and sets KUBECONFIG to its in-container path. A<br />securityContext with runAsUser is required so the generated script can<br />grant access to a private, per-container credential file. |  |  |


#### ContainerSecurityContext



ContainerSecurityContext is the supported subset of Kubernetes
container securityContext for generated Docker containers.



_Appears in:_
- [Container](#container)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `privileged` _boolean_ | Privileged runs the container with full access to the SONiC host. |  |  |
| `runAsUser` _integer_ | RunAsUser is the numeric Unix user ID used by the container. |  | Minimum: 0 <br /> |
| `runAsGroup` _integer_ | RunAsGroup is the numeric Unix group ID used by the container. It requires<br />runAsUser to be set as well. |  | Minimum: 0 <br /> |


#### EnrollmentApproval

_Underlying type:_ _string_

EnrollmentApproval selects how an enrollment certificate request of a
switch is approved.



_Appears in:_
- [SwitchEnrollment](#switchenrollment)

| Field | Description |
| --- | --- |
| `Automatic` | EnrollmentApprovalAutomatic lets the manager's approver approve the<br />request while the provisioning window is open.<br /> |
| `Manual` | EnrollmentApprovalManual holds the request until an operator approves<br />it, for sites that do not trust the provisioning network.<br /> |


#### External



External connects a VPC to an external router over eBGP. The intent
compiler produces, on the border switch, a SwitchL3Interface for the routed
port, a SwitchBGP instance in the VPC's VRF that advertises the VPC's Subnet
prefixes, and a SwitchBGPPeer for the external router, in Manage policy and
owned by the External.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `External` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[ExternalSpec](#externalspec)_ |  |  |  |
| `status` _[IntentStatus](#intentstatus)_ |  |  |  |


#### ExternalPeer



ExternalPeer is the external router's BGP session.



_Appears in:_
- [ExternalSpec](#externalspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `address` _[NetworkIP](#networkip)_ | Address is the external router's address on the link. |  | MaxLength: 45 <br /> |
| `asn` _integer_ | ASN is the external router's autonomous system number. |  | Format: int64 <br />Maximum: 4.294967295e+09 <br />Minimum: 1 <br /> |


#### ExternalSpec



ExternalSpec connects one VPC to an external router through a routed port
of one border switch.



_Appears in:_
- [External](#external)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `vpc` _string_ | VPC is the name of the VPC whose routes are exchanged. |  | MaxLength: 253 <br />MinLength: 1 <br /> |
| `switch` _string_ | Switch is the border switch. It must be selected by the VPC and have a<br />managed default-VRF SwitchBGP, whose ASN and router ID the VPC's BGP<br />instance uses. |  | MaxLength: 253 <br />MinLength: 1 <br />Pattern: `^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$` <br /> |
| `interfaceName` _string_ | InterfaceName is the routed port towards the external router. It is<br />bound to the VPC's VRF. |  | Pattern: `^(Ethernet(0\|[1-9][0-9]*)\|PortChannel(0\|[1-9][0-9]\{0,3\}))$` <br /> |
| `address` _[NetworkInterfaceAddress](#networkinterfaceaddress)_ | Address is the switch's interface address on the link, with its prefix<br />length. |  | MaxLength: 49 <br /> |
| `peer` _[ExternalPeer](#externalpeer)_ | Peer is the external router's BGP session. |  |  |
| `importPrefixes` _[NetworkPrefix](#networkprefix) array_ | ImportPrefixes are the prefixes accepted from the external router, for<br />example 0.0.0.0/0. Empty accepts nothing. |  | MaxItems: 256 <br />MaxLength: 49 <br /> |


#### Fabric



Fabric groups switches for fabric-wide operations, today the staged
rollout of SwitchConfig revisions. A Switch belongs to the Fabric named by
its label sonic.k8c.io/fabric.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `Fabric` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[FabricSpec](#fabricspec)_ | spec defines the desired state of the Fabric. |  |  |
| `status` _[FabricStatus](#fabricstatus)_ | status defines the observed state of the Fabric. |  |  |


#### FabricRollout



FabricRollout releases new SwitchConfig revisions to the switches of a
fabric in batches. A switch whose batch is not released keeps its current
SwitchConfig.



_Appears in:_
- [FabricSpec](#fabricspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `batchSize` _integer_ | BatchSize is the largest number of switches released together. | 1 | Maximum: 500 <br />Minimum: 1 <br /> |
| `stages` _[FabricRolloutStage](#fabricrolloutstage) array_ | Stages orders the rollout. Every switch of a stage is updated before<br />any switch of a later stage; switches that no stage selects come last.<br />Within a stage, switches are released in name order. A batch is<br />released only when every switch of its stage and of earlier stages<br />has been compiled against its current inputs. The two members of an<br />MLAG pair (from SwitchMLAG objects) are never released in the same<br />batch, and a switch is not released while its MLAG peer has not<br />applied its revision or rolled it back. |  | MaxItems: 16 <br /> |
| `spineSelector` _[LabelSelector](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#labelselector-v1-meta)_ | SpineSelector selects the spines. At most one of them is released per<br />batch, and none while another spine has not applied its revision or<br />rolled it back. |  |  |
| `pauseOnFailure` _boolean_ | PauseOnFailure pauses the rollout when a switch of the fabric rolls<br />back a revision it was released with (failedGeneration), whether it<br />is in the current batch or listed as stalled. Later batches then keep<br />their previous SwitchConfig until an operator resumes the rollout; a<br />failure resumed past does not pause the rollout again. Without it a<br />failed switch is recorded and the rollout continues. | true |  |
| `progressDeadlineSeconds` _integer_ | ProgressDeadlineSeconds is how long a batch may take to converge. A<br />batch that has not converged by then, for example because a switch is<br />unreachable, pauses the rollout with reason ProgressDeadlineExceeded<br />and lists the switches in status.rollout.stalled. | 600 | Maximum: 86400 <br />Minimum: 1 <br /> |
| `settleSeconds` _integer_ | SettleSeconds is how long the rollout waits, before it releases a<br />batch, after the newest pending revision of the fabric appeared. The<br />objects of one change reach the API server one by one; without this<br />wait the first switch compiled could be released before the change<br />reached an earlier stage. Objects of one change that are applied more<br />than SettleSeconds apart are two changes to the rollout. | 10 | Maximum: 3600 <br />Minimum: 0 <br /> |
| `paused` _boolean_ | Paused stops the release of further batches while it is true. A batch<br />that is already released still converges. |  |  |
| `resume` _string_ | Resume continues a rollout paused by a failure, the progress deadline<br />or a superseded revision, and ends an abort, when it is set to a new<br />value, for example a timestamp. The failed and stalled switches of the<br />current batch are left as they are. |  | MaxLength: 63 <br /> |
| `abort` _string_ | Abort stops the rollout when it is set to a new value. Until the<br />rollout is resumed, no batch is released, including revisions compiled<br />after the abort, and no written revision that was never sent to its<br />switch is sent. Switches that were already sent their new revision<br />keep it; to undo it, revert the change and resume. |  | MaxLength: 63 <br /> |


#### FabricRolloutPhase

_Underlying type:_ _string_

FabricRolloutPhase is the state of a Fabric's staged rollout.



_Appears in:_
- [FabricRolloutStatus](#fabricrolloutstatus)

| Field | Description |
| --- | --- |
| `Complete` | FabricRolloutComplete means no switch of the fabric waits for a newer<br />SwitchConfig revision.<br /> |
| `Progressing` | FabricRolloutProgressing means a batch is released or the next batch<br />is about to be.<br /> |
| `Paused` | FabricRolloutPaused means no further batch is released until the<br />cause clears (Manual) or an operator resumes the rollout (Failed,<br />ProgressDeadlineExceeded, Superseded).<br /> |
| `Degraded` | FabricRolloutDegraded means no switch waits for a batch, but a switch<br />listed in status.rollout.stalled or status.rollout.failed has not<br />applied the revision it was released with.<br /> |
| `Inactive` | FabricRolloutInactive means the manager runs without<br />--switchconfig-staged-rollout: every revision is written at once and<br />the rest of the status is no longer kept.<br /> |
| `Aborted` | FabricRolloutAborted means an operator aborted the rollout: no<br />revision is released, and no written revision that was never sent is<br />sent, until the rollout is resumed.<br /> |


#### FabricRolloutRelease



FabricRolloutRelease names one switch and one revision of its SwitchConfig.



_Appears in:_
- [FabricRolloutStatus](#fabricrolloutstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switch` _string_ | Switch is the name of the Switch. |  | MaxLength: 253 <br /> |
| `revision` _string_ | Revision is the SwitchConfig revision (see Switch<br />status.switchConfigRevision). |  | MaxLength: 64 <br /> |
| `switchlet` _boolean_ | Switchlet is set, in the batch, when the Switch's spec.configDelivery<br />was Switchlet when the revision was released, or at any rollout step<br />since. A switchlet applies whatever its SwitchConfig carries, so the<br />manager can tell that a revision was never applied only for a switch<br />whose spec.configDelivery was Push throughout. |  |  |
| `joined` _boolean_ | Joined is set when the rollout did not release the revision but<br />tracks the switch in the batch because it may be applying its written<br />generation on its own, outside the order of the rollout (a switchlet,<br />or an agent that refused a push as switchlet). The compiler does not<br />take such an entry as a release: it neither writes nor sends anything<br />for it. |  |  |
| `switchGeneration` _integer_ | SwitchGeneration is the Switch's metadata.generation at the release,<br />as an earlier build recorded it in the batch. It is kept in the schema<br />only so that the first rollout step of this build can read it (the<br />API server drops fields its schema does not know, also on read): a<br />release whose Switch changed since is converted to switchlet, as the<br />earlier build kept such a release in its batch, and the field is<br />cleared. This build never sets it. |  |  |


#### FabricRolloutStage



FabricRolloutStage selects the switches of one rollout stage.



_Appears in:_
- [FabricRollout](#fabricrollout)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | Name identifies the stage in status and events. |  | MaxLength: 63 <br />MinLength: 1 <br />Pattern: `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` <br /> |
| `selector` _[LabelSelector](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#labelselector-v1-meta)_ | Selector selects the switches of this stage by label. A switch belongs<br />to the first stage whose selector matches it. |  |  |


#### FabricRolloutStatus



FabricRolloutStatus is the state of a Fabric's staged rollout. It is all
the state the rollout has: a restarted manager continues from it.



_Appears in:_
- [FabricStatus](#fabricstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `phase` _[FabricRolloutPhase](#fabricrolloutphase)_ | Phase is Complete, Progressing, Paused, Aborted, Degraded or Inactive. |  |  |
| `reason` _string_ | Reason explains the phase. |  |  |
| `message` _string_ | Message describes the phase for humans. |  |  |
| `batch` _[FabricRolloutRelease](#fabricrolloutrelease) array_ | Batch lists the switches and revisions of the current batch. The<br />compiler writes a held revision only while it is listed here. A<br />switch leaves the batch when it has applied the revision with<br />healthy conditions, when a newer revision supersedes it before the<br />revision was sent to the switch, or when it leaves the fabric. |  | MaxItems: 500 <br /> |
| `batchNumber` _integer_ | BatchNumber counts the batches released by this Fabric. |  |  |
| `batchStartedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#time-v1-meta)_ | BatchStartedAt is when the current batch was released, or resumed. |  |  |
| `pendingSwitches` _integer_ | PendingSwitches counts the switches that wait for a newer revision. |  |  |
| `failed` _[FabricRolloutRelease](#fabricrolloutrelease) array_ | Failed lists switches that rolled back the revision they were<br />released with, until the switch's revision changes or the switch<br />leaves the fabric. With failedNotListedDigest it is also the record of<br />failures already reported: a failure recorded in neither pauses the<br />rollout (with pauseOnFailure). It lists at most 500 failures;<br />failedNotListed counts the others. |  | MaxItems: 500 <br /> |
| `failedNotListed` _integer_ | FailedNotListed counts the switches that rolled back the revision<br />they were released with and do not fit into failed. |  |  |
| `failedNotListedDigest` _string_ | FailedNotListedDigest is a digest of the failures counted in<br />failedNotListed (switch and revision of each). The rollout pauses<br />(with pauseOnFailure) when the failures not listed in failed differ<br />from those it recorded here, and moves a counted failure into failed<br />without pausing again while they do not. |  | MaxLength: 64 <br /> |
| `stalled` _string array_ | Stalled lists switches that were sent a revision and have not applied<br />it, and that the rollout does not wait for: those of a batch that<br />passed the progress deadline or was paused as Superseded, those an<br />abort took out of the batch, and any other switch whose written<br />revision (other than its first) has not converged. A resume keeps<br />them here; a switch leaves the list when it applies its revision, rolls<br />it back (it is then listed in failed), is released again or leaves the<br />fabric. It lists at most 500 switches; stalledNotListed counts the<br />others. |  | MaxItems: 500 <br /> |
| `stalledNotListed` _integer_ | StalledNotListed counts the stalled switches that do not fit into<br />stalled. |  |  |
| `aborted` _boolean_ | Aborted is set by a new spec.rollout.abort value and cleared by a new<br />spec.rollout.resume value. While it is set no revision is released. |  |  |
| `observedResume` _string_ | ObservedResume is the spec.rollout.resume value last acted on. |  |  |
| `observedAbort` _string_ | ObservedAbort is the spec.rollout.abort value last acted on. |  |  |


#### FabricSpec



FabricSpec defines the desired state of a Fabric. Switches join a Fabric
with the label sonic.k8c.io/fabric=<fabric name>.



_Appears in:_
- [Fabric](#fabric)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `rollout` _[FabricRollout](#fabricrollout)_ | Rollout releases new SwitchConfig revisions in batches. Without it,<br />each switch gets a new revision as soon as it is compiled. It takes<br />effect only while the manager runs with --switchconfig-staged-rollout. |  |  |


#### FabricStatus



FabricStatus defines the observed state of a Fabric.



_Appears in:_
- [Fabric](#fabric)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `rollout` _[FabricRolloutStatus](#fabricrolloutstatus)_ | Rollout reports the staged rollout. It is written only while the<br />manager runs with --switchconfig-staged-rollout and spec.rollout is set. |  |  |


#### HostPathVolumeSource



HostPathVolumeSource represents a host directory or file mounted into a
Switch container.



_Appears in:_
- [Volume](#volume)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `path` _string_ | Path is the absolute path on the SONiC host. |  |  |
| `type` _[HostPathType](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#hostpathtype-v1-core)_ | Type describes the expected host-path type, following the Kubernetes Pod<br />hostPath API. Generated ZTP does not create missing paths. |  |  |


#### HostResourceStatus







_Appears in:_
- [SwitchManagement](#switchmanagement)
- [SwitchSystem](#switchsystem)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `observedGeneration` _integer_ |  |  |  |
| `configurationVerified` _boolean_ |  |  |  |
| `runtimeVerified` _boolean_ |  |  |  |
| `persistenceVerified` _boolean_ |  |  |  |
| `gatewayVerified` _boolean_ |  |  |  |
| `recovery` _string_ |  |  |  |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#condition-v1-meta) array_ |  |  |  |


#### HostSecretKeyReference







_Appears in:_
- [SystemSNMP](#systemsnmp)
- [SystemSNMPUser](#systemsnmpuser)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `namespace` _string_ |  |  | MaxLength: 63 <br />MinLength: 1 <br /> |
| `name` _string_ |  |  | MaxLength: 253 <br />MinLength: 1 <br /> |
| `key` _string_ |  |  | MaxLength: 253 <br />MinLength: 1 <br /> |


#### IntentCreation



IntentCreation is the write-ahead record of a device object the intent
compiler is about to create: it is written into the intent object's status
before the object is created, so that the compiler recognizes its own
object when the status write that records its UID fails (a crash, a
conflict). An object it matches is taken as the product only when it
carries no member the intent object did not ask for (see the
documentation); its UID is then recorded and the record dropped.



_Appears in:_
- [IntentStatus](#intentstatus)
- [SubnetStatus](#subnetstatus)
- [VPCStatus](#vpcstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `kind` _string_ | Kind is the device kind, for example SwitchVLAN. |  |  |
| `switch` _string_ | Switch is the switch the device object configures. |  |  |
| `name` _string_ | Name is the name the object is created under, when it is created under<br />a fixed name. |  |  |
| `generateName` _string_ | GenerateName is the generateName the object is created under, when it<br />is created under a generated name (the API server appends five<br />characters). |  |  |


#### IntentDeviceObject



IntentDeviceObject names one device object an intent object produced.



_Appears in:_
- [IntentStatus](#intentstatus)
- [SubnetStatus](#subnetstatus)
- [VPCStatus](#vpcstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `kind` _string_ | Kind is the device kind, for example SwitchVLAN. |  |  |
| `name` _string_ | Name is the device object's name. |  |  |
| `switch` _string_ | Switch is the switch the device object configures. |  |  |
| `uid` _[UID](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#uid-types-pkg)_ | UID is the UID of the device object the intent compiler created. Only<br />the manager writes an intent object's status, so the UID recorded here<br />is the evidence that the intent compiler created (or took, see the<br />documentation) exactly that object; its name, labels and owner<br />references are no such evidence. A status written by an earlier version<br />lists objects without UID; the object of that name is then taken as the<br />product once and its UID recorded. |  |  |


#### IntentStatus



IntentStatus is shared by the intent kinds.



_Appears in:_
- [External](#external)
- [SubnetStatus](#subnetstatus)
- [VPCPeering](#vpcpeering)
- [VPCStatus](#vpcstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `creating` _[IntentCreation](#intentcreation) array_ | Creating lists the device objects the intent compiler started to create<br />and has not recorded in deviceObjects yet (write-ahead records, see<br />IntentCreation). |  |  |
| `observedGeneration` _integer_ | ObservedGeneration is the generation the intent compiler last processed. |  |  |
| `switches` _string array_ | Switches lists the switches the intent object is compiled for, in name<br />order. |  |  |
| `deviceObjects` _[IntentDeviceObject](#intentdeviceobject) array_ | DeviceObjects lists the device objects produced for this intent object,<br />in kind and name order, with their UIDs. It is the intent compiler's<br />only record of which device objects are its products: an object that is<br />not listed here (by UID) is never treated as one, whatever its name,<br />labels or owner references. |  |  |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#condition-v1-meta) array_ | Conditions are Compiled and Applied. Each aggregates the condition of<br />the same type of every produced device object; the message names the<br />objects that are not yet True. |  |  |


#### MLAGPortChannel

_Underlying type:_ _string_



_Validation:_
- MaxLength: 32
- Pattern: `^PortChannel(0|[1-9][0-9]{0,3})$`

_Appears in:_
- [SwitchConfigMLAG](#switchconfigmlag)
- [SwitchMLAGSpec](#switchmlagspec)



#### Management







_Appears in:_
- [SwitchSpec](#switchspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `host` _string_ |  |  |  |
| `port` _string_ |  |  |  |
| `credentials` _[ObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectreference-v1-core)_ |  |  |  |


#### ManagementAddress







_Appears in:_
- [SwitchConfigManagement](#switchconfigmanagement)
- [SwitchManagementSpec](#switchmanagementspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `prefix` _[NetworkInterfaceAddress](#networkinterfaceaddress)_ |  |  | MaxLength: 49 <br /> |
| `gateway` _[NetworkIP](#networkip)_ | Gateway is on-link and of the same address family as Prefix. |  | MaxLength: 45 <br /> |


#### NTPMakeStep







_Appears in:_
- [SystemNTP](#systemntp)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `thresholdSeconds` _integer_ |  |  | Maximum: 86400 <br />Minimum: 1 <br /> |
| `limit` _integer_ |  |  | Maximum: 10 <br />Minimum: 1 <br /> |


#### Neighbor



Neighbor represents a connected neighbor device.



_Appears in:_
- [SwitchInterfaceStatus](#switchinterfacestatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `macAddress` _string_ | MacAddress is the MAC address of the neighbor device. |  |  |
| `systemName` _string_ | SystemName is the name of the neighbor device. |  |  |
| `interfaceHandle` _string_ | InterfaceHandle is the name of the remote switch interface. |  |  |


#### NetworkIP

_Underlying type:_ _string_

NetworkIP is an unscoped IPv4 or IPv6 address, never an IPv4-mapped IPv6 address.

_Validation:_
- MaxLength: 45

_Appears in:_
- [ExternalPeer](#externalpeer)
- [ManagementAddress](#managementaddress)
- [StaticRouteNextHop](#staticroutenexthop)
- [SubnetSpec](#subnetspec)
- [SwitchBGPPeerSpec](#switchbgppeerspec)
- [SwitchConfigBGPPeer](#switchconfigbgppeer)
- [SwitchConfigEVPNPeer](#switchconfigevpnpeer)
- [SwitchEVPNPeerSpec](#switchevpnpeerspec)



#### NetworkInterfaceAddress

_Underlying type:_ _string_

NetworkInterfaceAddress deliberately retains host bits.

_Validation:_
- MaxLength: 49

_Appears in:_
- [ExternalSpec](#externalspec)
- [ManagementAddress](#managementaddress)
- [SwitchConfigL3Interface](#switchconfigl3interface)
- [SwitchL3InterfaceSpec](#switchl3interfacespec)



#### NetworkManagementPolicy

_Underlying type:_ _string_

NetworkManagementPolicy permits writes only with the manager and agent gates.

_Validation:_
- Enum: [Observe Manage]

_Appears in:_
- [NetworkResourceSpec](#networkresourcespec)
- [SwitchACLBindingSpec](#switchaclbindingspec)
- [SwitchACLPolicySpec](#switchaclpolicyspec)
- [SwitchBGPPeerSpec](#switchbgppeerspec)
- [SwitchBGPSpec](#switchbgpspec)
- [SwitchBufferPGSpec](#switchbufferpgspec)
- [SwitchBufferPoolSpec](#switchbufferpoolspec)
- [SwitchBufferProfileSpec](#switchbufferprofilespec)
- [SwitchBufferQueueSpec](#switchbufferqueuespec)
- [SwitchDHCPRelaySpec](#switchdhcprelayspec)
- [SwitchEVPNPeerSpec](#switchevpnpeerspec)
- [SwitchEVPNSpec](#switchevpnspec)
- [SwitchFRRMigrationSpec](#switchfrrmigrationspec)
- [SwitchInterfaceSpec](#switchinterfacespec)
- [SwitchL3InterfaceSpec](#switchl3interfacespec)
- [SwitchMLAGSpec](#switchmlagspec)
- [SwitchManagementSpec](#switchmanagementspec)
- [SwitchPortChannelSpec](#switchportchannelspec)
- [SwitchQoSBindingSpec](#switchqosbindingspec)
- [SwitchQoSMapSpec](#switchqosmapspec)
- [SwitchSchedulerSpec](#switchschedulerspec)
- [SwitchStaticRouteSpec](#switchstaticroutespec)
- [SwitchSystemSpec](#switchsystemspec)
- [SwitchVLANVNISpec](#switchvlanvnispec)
- [SwitchVRFSpec](#switchvrfspec)
- [SwitchVXLANTunnelSpec](#switchvxlantunnelspec)

| Field | Description |
| --- | --- |
| `Observe` |  |
| `Manage` |  |


#### NetworkPrefix

_Underlying type:_ _string_

NetworkPrefix is a canonical network prefix, not an interface address.

_Validation:_
- MaxLength: 49

_Appears in:_
- [ACLRule](#aclrule)
- [ExternalSpec](#externalspec)
- [SubnetSpec](#subnetspec)
- [SwitchBGPPeerSpec](#switchbgppeerspec)
- [SwitchBGPSpec](#switchbgpspec)
- [SwitchConfigBGP](#switchconfigbgp)
- [SwitchConfigBGPPeer](#switchconfigbgppeer)
- [SwitchConfigStaticRoute](#switchconfigstaticroute)
- [SwitchStaticRouteSpec](#switchstaticroutespec)



#### NetworkResourceSpec



NetworkResourceSpec is shared by the allowlisted network resources.



_Appears in:_
- [SwitchACLBindingSpec](#switchaclbindingspec)
- [SwitchACLPolicySpec](#switchaclpolicyspec)
- [SwitchBGPPeerSpec](#switchbgppeerspec)
- [SwitchBGPSpec](#switchbgpspec)
- [SwitchBufferPGSpec](#switchbufferpgspec)
- [SwitchBufferPoolSpec](#switchbufferpoolspec)
- [SwitchBufferProfileSpec](#switchbufferprofilespec)
- [SwitchBufferQueueSpec](#switchbufferqueuespec)
- [SwitchDHCPRelaySpec](#switchdhcprelayspec)
- [SwitchEVPNPeerSpec](#switchevpnpeerspec)
- [SwitchEVPNSpec](#switchevpnspec)
- [SwitchFRRMigrationSpec](#switchfrrmigrationspec)
- [SwitchL3InterfaceSpec](#switchl3interfacespec)
- [SwitchMLAGSpec](#switchmlagspec)
- [SwitchManagementSpec](#switchmanagementspec)
- [SwitchPortChannelSpec](#switchportchannelspec)
- [SwitchQoSBindingSpec](#switchqosbindingspec)
- [SwitchQoSMapSpec](#switchqosmapspec)
- [SwitchSchedulerSpec](#switchschedulerspec)
- [SwitchStaticRouteSpec](#switchstaticroutespec)
- [SwitchSystemSpec](#switchsystemspec)
- [SwitchVLANVNISpec](#switchvlanvnispec)
- [SwitchVRFSpec](#switchvrfspec)
- [SwitchVXLANTunnelSpec](#switchvxlantunnelspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |


#### NetworkResourceStatus



NetworkResourceStatus reports independent proof, not inferred forwarding health.



_Appears in:_
- [SwitchACLBinding](#switchaclbinding)
- [SwitchACLPolicy](#switchaclpolicy)
- [SwitchBGP](#switchbgp)
- [SwitchBGPPeer](#switchbgppeer)
- [SwitchBufferPG](#switchbufferpg)
- [SwitchBufferPool](#switchbufferpool)
- [SwitchBufferProfile](#switchbufferprofile)
- [SwitchBufferQueue](#switchbufferqueue)
- [SwitchDHCPRelay](#switchdhcprelay)
- [SwitchEVPN](#switchevpn)
- [SwitchEVPNPeer](#switchevpnpeer)
- [SwitchFRRMigration](#switchfrrmigration)
- [SwitchInterfaceStatus](#switchinterfacestatus)
- [SwitchL3Interface](#switchl3interface)
- [SwitchMLAG](#switchmlag)
- [SwitchPortChannel](#switchportchannel)
- [SwitchQoSBinding](#switchqosbinding)
- [SwitchQoSMap](#switchqosmap)
- [SwitchScheduler](#switchscheduler)
- [SwitchStaticRoute](#switchstaticroute)
- [SwitchVLANVNI](#switchvlanvni)
- [SwitchVRF](#switchvrf)
- [SwitchVXLANTunnel](#switchvxlantunnel)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `observedGeneration` _integer_ |  |  |  |
| `exists` _boolean_ |  |  |  |
| `configurationVerified` _boolean_ |  |  |  |
| `runtimeVerified` _boolean_ |  |  |  |
| `persistenceVerified` _boolean_ |  |  |  |
| `observed` _[RawExtension](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#rawextension-runtime-pkg)_ | Observed preserves the agent's structured observation without interpreting it. |  | Type: object <br /> |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#condition-v1-meta) array_ | Ready, Synced, ConfigurationReady, RuntimeReady and PersistenceReady are independent. |  |  |


#### NetworkSwitchReference







_Appears in:_
- [NetworkResourceSpec](#networkresourcespec)
- [SwitchACLBindingSpec](#switchaclbindingspec)
- [SwitchACLPolicySpec](#switchaclpolicyspec)
- [SwitchBGPPeerSpec](#switchbgppeerspec)
- [SwitchBGPSpec](#switchbgpspec)
- [SwitchBufferPGSpec](#switchbufferpgspec)
- [SwitchBufferPoolSpec](#switchbufferpoolspec)
- [SwitchBufferProfileSpec](#switchbufferprofilespec)
- [SwitchBufferQueueSpec](#switchbufferqueuespec)
- [SwitchDHCPRelaySpec](#switchdhcprelayspec)
- [SwitchEVPNPeerSpec](#switchevpnpeerspec)
- [SwitchEVPNSpec](#switchevpnspec)
- [SwitchFRRMigrationSpec](#switchfrrmigrationspec)
- [SwitchL3InterfaceSpec](#switchl3interfacespec)
- [SwitchMLAGSpec](#switchmlagspec)
- [SwitchManagementSpec](#switchmanagementspec)
- [SwitchPortChannelSpec](#switchportchannelspec)
- [SwitchQoSBindingSpec](#switchqosbindingspec)
- [SwitchQoSMapSpec](#switchqosmapspec)
- [SwitchSchedulerSpec](#switchschedulerspec)
- [SwitchStaticRouteSpec](#switchstaticroutespec)
- [SwitchSystemSpec](#switchsystemspec)
- [SwitchVLANVNISpec](#switchvlanvnispec)
- [SwitchVRFSpec](#switchvrfspec)
- [SwitchVXLANTunnelSpec](#switchvxlantunnelspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  | MaxLength: 253 <br />MinLength: 1 <br />Pattern: `^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$` <br /> |


#### NetworkVRFName

_Underlying type:_ _string_

NetworkVRFName excludes management VRFs; default is the global routing table.

_Validation:_
- MaxLength: 15
- Pattern: `^(default|Vrf[A-Za-z0-9_-]{1,12})$`

_Appears in:_
- [SwitchBGPPeerSpec](#switchbgppeerspec)
- [SwitchBGPSpec](#switchbgpspec)
- [SwitchConfigBGP](#switchconfigbgp)
- [SwitchConfigBGPPeer](#switchconfigbgppeer)
- [SwitchConfigL3Interface](#switchconfigl3interface)
- [SwitchConfigStaticRoute](#switchconfigstaticroute)
- [SwitchDHCPRelaySpec](#switchdhcprelayspec)
- [SwitchEVPNPeerSpec](#switchevpnpeerspec)
- [SwitchL3InterfaceSpec](#switchl3interfacespec)
- [SwitchStaticRouteSpec](#switchstaticroutespec)



#### NextBootMode

_Underlying type:_ _string_

NextBootMode describes the desired behavior of the switch's next boot.
Providers translate this high-level intent to their platform-specific boot
mechanism. For SONiC, InstallOS enters ONIE install discovery.



_Appears in:_
- [SwitchSpec](#switchspec)

| Field | Description |
| --- | --- |
| `None` | NextBootModeNone leaves the normal installed network OS boot path intact.<br /> |
| `InstallOS` | NextBootModeInstallOS enters the platform's OS installation/discovery flow.<br /> |


#### OperationState

_Underlying type:_ _string_





_Appears in:_
- [SwitchInterfaceStatus](#switchinterfacestatus)

| Field | Description |
| --- | --- |
| `Up` |  |
| `Down` |  |
| `Unknown` |  |


#### OwnershipKey

_Underlying type:_ _string_

OwnershipKey is a key within an ownership table, such as Ethernet0 or
Vlan10|Ethernet0.

_Validation:_
- MaxLength: 256
- MinLength: 1
- Pattern: `^[^\s]+$`

_Appears in:_
- [SwitchConfigObservedTable](#switchconfigobservedtable)
- [SwitchConfigSharedKey](#switchconfigsharedkey)



#### OwnershipTable

_Underlying type:_ _string_

OwnershipTable is a table name in the driver's native key space, such as PORT.

_Validation:_
- MaxLength: 64
- MinLength: 1
- Pattern: `^[A-Z][A-Z0-9_]*$`

_Appears in:_
- [SwitchConfigObservedTable](#switchconfigobservedtable)
- [SwitchConfigSharedKey](#switchconfigsharedkey)



#### PendingEnrollmentGrant



PendingEnrollmentGrant names the enrollment certificate request for which
the CSR approver recorded status.enrolledProvisioningGeneration before it
approved the request.



_Appears in:_
- [SwitchStatus](#switchstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `certificateSigningRequest` _string_ | CertificateSigningRequest is the name of the request. |  | MaxLength: 253 <br /> |
| `uid` _string_ | UID is the UID of the request. |  | MaxLength: 128 <br /> |
| `provisioningGeneration` _integer_ | ProvisioningGeneration is the generation recorded for the request. |  |  |
| `previousEnrolledProvisioningGeneration` _integer_ | PreviousEnrolledProvisioningGeneration is<br />status.enrolledProvisioningGeneration before it was recorded for the<br />request; it is set back to it if the request is denied. |  |  |


#### PendingSwitchConfig



PendingSwitchConfig describes a SwitchConfig revision that waits for its
rollout batch.



_Appears in:_
- [SwitchStatus](#switchstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `revision` _string_ | Revision is the held revision. |  | MaxLength: 64 <br /> |
| `fabric` _string_ | Fabric is the Fabric whose rollout holds it. |  | MaxLength: 253 <br /> |
| `since` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#time-v1-meta)_ | Since is when the compiler first held this revision. |  |  |


#### PortSpec







_Appears in:_
- [SwitchSpec](#switchspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  |  |


#### PortStatus



PortStatus defines the observed state of a port on the Switch.



_Appears in:_
- [SwitchStatus](#switchstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | Name is the name of the port. |  |  |
| `interfaceRefs` _[LocalObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#localobjectreference-v1-core) array_ | InterfaceRefs lists the references to Interfaces connected to this port. |  |  |


#### QoSMapEntry







_Appears in:_
- [SwitchConfigQoSMap](#switchconfigqosmap)
- [SwitchQoSMapSpec](#switchqosmapspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `from` _integer_ |  |  | Format: int64 <br />Maximum: 4.294967295e+09 <br />Minimum: 0 <br /> |
| `to` _integer_ |  |  | Format: int64 <br />Maximum: 4.294967295e+09 <br />Minimum: 0 <br /> |


#### QoSPolicyName

_Underlying type:_ _string_

QoSPolicyName is the native map or scheduler identifier.

_Validation:_
- MaxLength: 32
- Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]{0,31}$`

_Appears in:_
- [QoSQueueBinding](#qosqueuebinding)
- [SwitchConfigPortQoS](#switchconfigportqos)
- [SwitchConfigQoSMap](#switchconfigqosmap)
- [SwitchConfigScheduler](#switchconfigscheduler)
- [SwitchQoSBindingSpec](#switchqosbindingspec)
- [SwitchQoSMapSpec](#switchqosmapspec)
- [SwitchSchedulerSpec](#switchschedulerspec)



#### QoSQueueBinding







_Appears in:_
- [SwitchConfigPortQoS](#switchconfigportqos)
- [SwitchQoSBindingSpec](#switchqosbindingspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `index` _integer_ |  |  | Format: int64 <br />Maximum: 4.294967295e+09 <br />Minimum: 0 <br /> |
| `scheduler` _[QoSPolicyName](#qospolicyname)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |


#### RedundancyIPv4

_Underlying type:_ _string_



_Validation:_
- MaxLength: 15

_Appears in:_
- [SwitchConfigMLAG](#switchconfigmlag)
- [SwitchConfigVXLAN](#switchconfigvxlan)
- [SwitchMLAGSpec](#switchmlagspec)
- [SwitchVXLANTunnelSpec](#switchvxlantunnelspec)



#### RedundancyName

_Underlying type:_ _string_

RedundancyName is a native SONiC identifier, never a table key or command.

_Validation:_
- MaxLength: 32
- MinLength: 1
- Pattern: `^[A-Za-z][A-Za-z0-9_-]*$`

_Appears in:_
- [SwitchConfigVXLAN](#switchconfigvxlan)
- [SwitchEVPNSpec](#switchevpnspec)
- [SwitchVLANVNISpec](#switchvlanvnispec)
- [SwitchVXLANTunnelSpec](#switchvxlantunnelspec)



#### RouteIdentifier

_Underlying type:_ _string_

RouteIdentifier accepts the two-octet ASN, four-octet ASN, and IPv4 forms.

_Validation:_
- MaxLength: 21
- Pattern: `^((0|[1-9][0-9]{0,9})|([0-9]{1,3}\.){3}[0-9]{1,3}):(0|[1-9][0-9]{0,9})$`

_Appears in:_
- [SubnetStatus](#subnetstatus)
- [SwitchConfigEVPNPeer](#switchconfigevpnpeer)
- [SwitchConfigL2VNI](#switchconfigl2vni)
- [SwitchEVPNPeerSpec](#switchevpnpeerspec)
- [SwitchVLANVNISpec](#switchvlanvnispec)



#### StaticRouteNextHop







_Appears in:_
- [SwitchConfigStaticRoute](#switchconfigstaticroute)
- [SwitchStaticRouteSpec](#switchstaticroutespec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `address` _[NetworkIP](#networkip)_ |  |  | MaxLength: 45 <br /> |
| `interfaceName` _string_ |  |  | MaxLength: 32 <br />Pattern: `^(Ethernet(0\|[1-9][0-9]*)\|PortChannel(0\|[1-9][0-9]\{0,3\})\|Vlan[1-9][0-9]\{0,3\})$` <br /> |
| `distance` _integer_ |  | 1 | Maximum: 255 <br />Minimum: 1 <br /> |


#### Subnet



Subnet is a Layer-2 segment of a VPC, stretched over EVPN. The intent
compiler produces, per switch of the VPC, a SwitchVLAN and a SwitchVLANVNI,
in Manage policy and owned by the Subnet. It produces no gateway VLAN
interface while the switch agent does not support IRB (condition Gateway).





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `Subnet` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SubnetSpec](#subnetspec)_ |  |  |  |
| `status` _[SubnetStatus](#subnetstatus)_ |  |  |  |


#### SubnetAttachment



SubnetAttachment attaches one switch port or port channel to the Subnet.



_Appears in:_
- [SubnetSpec](#subnetspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switch` _string_ | Switch is the name of a switch selected by the Subnet's VPC. |  | MaxLength: 253 <br />MinLength: 1 <br />Pattern: `^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$` <br /> |
| `interfaceName` _string_ | InterfaceName is the canonical SONiC Ethernet or PortChannel name. |  | Pattern: `^(Ethernet(0\|[1-9][0-9]*)\|PortChannel(0\|[1-9][0-9]\{0,3\}))$` <br /> |
| `tagged` _boolean_ | Tagged carries the Subnet's VLAN tagged. Otherwise it is the port's<br />untagged VLAN. |  |  |


#### SubnetReleasedVLAN



SubnetReleasedVLAN is a SwitchVLAN as the intent compiler released it.



_Appears in:_
- [SubnetStatus](#subnetstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | Name of the SwitchVLAN. |  |  |
| `uid` _[UID](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#uid-types-pkg)_ | UID of the SwitchVLAN object. |  |  |
| `switch` _string_ | Switch the SwitchVLAN is on. |  |  |
| `vlanID` _integer_ | VLANID of the SwitchVLAN. |  |  |
| `members` _[SwitchVLANMember](#switchvlanmember) array_ | Members of the SwitchVLAN when it was released. |  | MaxItems: 512 <br /> |


#### SubnetSpec



SubnetSpec is one Layer-2 segment inside a VPC.



_Appears in:_
- [Subnet](#subnet)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `vpc` _string_ | VPC is the name of the VPC the Subnet belongs to. |  | MaxLength: 253 <br />MinLength: 1 <br /> |
| `prefix` _[NetworkPrefix](#networkprefix)_ | Prefix is the Subnet's network prefix. |  | MaxLength: 49 <br /> |
| `gateway` _[NetworkIP](#networkip)_ | Gateway is the anycast gateway address for the VLAN interface of every<br />switch of the VPC. Defaults to the first address of the prefix. It is<br />validated but not configured yet: the switch agent refuses a VLAN<br />interface on a VLAN with an L2VNI (IRB is not supported), so the<br />Subnet's Gateway condition is False with reason IRBNotSupported. |  | MaxLength: 45 <br /> |
| `attachments` _[SubnetAttachment](#subnetattachment) array_ | Attachments are the switch ports in the Subnet. |  | MaxItems: 512 <br /> |


#### SubnetStatus



SubnetStatus records the identifiers allocated to the Subnet.



_Appears in:_
- [Subnet](#subnet)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `creating` _[IntentCreation](#intentcreation) array_ | Creating lists the device objects the intent compiler started to create<br />and has not recorded in deviceObjects yet (write-ahead records, see<br />IntentCreation). |  |  |
| `observedGeneration` _integer_ | ObservedGeneration is the generation the intent compiler last processed. |  |  |
| `switches` _string array_ | Switches lists the switches the intent object is compiled for, in name<br />order. |  |  |
| `deviceObjects` _[IntentDeviceObject](#intentdeviceobject) array_ | DeviceObjects lists the device objects produced for this intent object,<br />in kind and name order, with their UIDs. It is the intent compiler's<br />only record of which device objects are its products: an object that is<br />not listed here (by UID) is never treated as one, whatever its name,<br />labels or owner references. |  |  |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#condition-v1-meta) array_ | Conditions are Compiled and Applied. Each aggregates the condition of<br />the same type of every produced device object; the message names the<br />objects that are not yet True. |  |  |
| `vlanID` _integer_ | VLANID is the VLAN allocated to the Subnet on every switch of its VPC.<br />It is allocated once and kept for the life of the Subnet, also across<br />manager restarts. |  |  |
| `vni` _integer_ | VNI is the L2VNI allocated to the Subnet. Allocated like VLANID. |  |  |
| `routeTarget` _[RouteIdentifier](#routeidentifier)_ | RouteTarget is the import and export route target of the Subnet's<br />L2VNI. Allocated like VLANID. |  | MaxLength: 21 <br />Pattern: `^((0\|[1-9][0-9]\{0,9\})\|([0-9]\{1,3\}\.)\{3\}[0-9]\{1,3\}):(0\|[1-9][0-9]\{0,9\})$` <br /> |
| `releasedVLANs` _[SubnetReleasedVLAN](#subnetreleasedvlan) array_ | ReleasedVLANs records the SwitchVLANs with members that the intent<br />compiler released while the Subnet exists, for example because their<br />switch left the VPC. Only the intent compiler writes the Subnet's<br />status, so a record here proves that the SwitchVLAN object (by UID) is<br />one the Subnet itself released. The Subnet takes such a SwitchVLAN back<br />when its switch is in the VPC again and the object is unchanged since<br />the release. |  | MaxItems: 512 <br /> |
| `vlanMembers` _[SubnetVLANMembers](#subnetvlanmembers) array_ | VLANMembers records, per switch, every port the intent compiler has<br />decided to put into the Subnet's SwitchVLAN on that switch. A port is<br />recorded before the SwitchVLAN carries it, and stays recorded while it<br />may be in the VLAN on the switch: until the SwitchVLAN is released or,<br />with --deliver-switchconfig, until the switch confirmed that the port<br />is no longer a member. Only the intent compiler<br />writes the Subnet's status, so a member of the Subnet's SwitchVLAN that<br />is not recorded here was not put there by the intent compiler; a<br />recorded port is held by the Subnet even while its SwitchVLAN does not<br />exist. |  | MaxItems: 1024 <br /> |
| `vlanMembersRecorded` _boolean_ | VLANMembersRecorded is set by an intent compiler that records members<br />in VLANMembers, at its first write of the Subnet's status. A status<br />that lists device objects but does not have it was written by a<br />version without member records: only then are the members of the<br />Subnet's SwitchVLANs that the status lists and an attachment asks for<br />recorded from the SwitchVLANs. A Subnet whose status was lost never<br />re-learns members or values from device objects. |  |  |


#### SubnetVLANMembers



SubnetVLANMembers are the ports the intent compiler put into the Subnet's
SwitchVLAN on one switch.



_Appears in:_
- [SubnetStatus](#subnetstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switch` _string_ | Switch is the name of the switch. |  |  |
| `members` _[SwitchVLANMember](#switchvlanmember) array_ | Members of the Subnet's SwitchVLAN on the switch. |  | MaxItems: 512 <br /> |


#### Switch



Switch is the Schema for the switch API





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `Switch` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchSpec](#switchspec)_ | spec defines the desired state of Switch |  |  |
| `status` _[SwitchStatus](#switchstatus)_ | status defines the observed state of Switch |  |  |


#### SwitchACLBinding









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchACLBinding` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchACLBindingSpec](#switchaclbindingspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchACLBindingSpec



SwitchACLBindingSpec attaches a complete, applied ingress policy to data ports.



_Appears in:_
- [SwitchACLBinding](#switchaclbinding)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `policy` _[TrafficPolicyName](#trafficpolicyname)_ |  |  | MaxLength: 64 <br />Pattern: `^[A-Za-z][A-Za-z0-9_-]\{0,63\}$` <br /> |
| `interfaces` _string array_ |  |  | MaxItems: 256 <br />MinItems: 1 <br />items:MaxLength: 32 <br />items:Pattern: ^(Ethernet(0\|[1-9][0-9]*)\|PortChannel(0\|[1-9][0-9]\{0,3\}))$ <br /> |


#### SwitchACLPolicy









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchACLPolicy` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchACLPolicySpec](#switchaclpolicyspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchACLPolicySpec



SwitchACLPolicySpec stages an unbound ingress table with an explicit priority-1 catchall.



_Appears in:_
- [SwitchACLPolicy](#switchaclpolicy)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `name` _[TrafficPolicyName](#trafficpolicyname)_ |  |  | MaxLength: 64 <br />Pattern: `^[A-Za-z][A-Za-z0-9_-]\{0,63\}$` <br /> |
| `family` _string_ |  |  | Enum: [IPv4 IPv6] <br /> |
| `defaultAction` _[ACLAction](#aclaction)_ |  |  | Enum: [Permit Drop] <br /> |
| `rules` _[ACLRule](#aclrule) array_ |  |  | MaxItems: 256 <br /> |


#### SwitchArtifact









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchArtifact` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchArtifactSpec](#switchartifactspec)_ |  |  |  |
| `status` _[SwitchArtifactStatus](#switchartifactstatus)_ |  |  |  |


#### SwitchArtifactRollout



SwitchArtifactRollout releases one SwitchArtifact declaration to many
switches in batches. It writes one SwitchArtifact per switch, labelled
sonic.k8c.io/artifact-rollout, and never deletes one.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchArtifactRollout` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchArtifactRolloutSpec](#switchartifactrolloutspec)_ |  |  |  |
| `status` _[SwitchArtifactRolloutStatus](#switchartifactrolloutstatus)_ |  |  |  |


#### SwitchArtifactRolloutRelease



SwitchArtifactRolloutRelease is a switch released with a revision.



_Appears in:_
- [SwitchArtifactRolloutStatus](#switchartifactrolloutstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switch` _string_ |  |  | MaxLength: 253 <br /> |
| `artifact` _string_ | Artifact is the name of the switch's SwitchArtifact. |  | MaxLength: 253 <br /> |
| `revision` _string_ |  |  | MaxLength: 64 <br /> |
| `identity` _string_ | Identity is, for a failure, the artifact identity the switch rolled<br />back (SwitchArtifact status.identity). |  | MaxLength: 64 <br /> |
| `reason` _string_ | Reason is, for a failure, RolledBack or Rejected. |  | MaxLength: 64 <br /> |
| `message` _string_ | Message is, for a failure, what the API server reported; for a release<br />in the batch that is not written yet, the last write error. |  | MaxLength: 1024 <br /> |
| `written` _boolean_ | Written is set, for a release in the batch, once the rollout has seen<br />its SwitchArtifact carry it. A written release whose SwitchArtifact is<br />deleted may still be in flight on the switch: it is waited for in the<br />batch until the progress deadline and then in stalled until<br />spec.resume, and until then no rollout or SwitchArtifact changes<br />another member of its groups. |  |  |
| `spine` _boolean_ | Spine records that the switch was a spine when it was released. |  |  |
| `mlagGroup` _string_ | MLAGGroup records the switch and its MLAG peers, comma-separated in<br />name order, when it was released. |  | MaxLength: 1024 <br /> |


#### SwitchArtifactRolloutSpec



SwitchArtifactRolloutSpec releases one artifact declaration to the
switches a label selector selects, in batches, and pauses when a switch
rolls the declaration back.



_Appears in:_
- [SwitchArtifactRollout](#switchartifactrollout)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `selector` _[LabelSelector](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#labelselector-v1-meta)_ | Selector selects the Switches the rollout manages by label. |  |  |
| `template` _[SwitchArtifactTemplateSpec](#switchartifacttemplatespec)_ | Template is the SwitchArtifact spec released to each switch. |  |  |
| `retainSlots` _string array_ | RetainSlots are taken from each switch's existing SwitchArtifact<br />instead of the template, for per-switch content. The agent's TLS pair<br />(AgentCertificate, AgentKey) can never be declared in the template, so<br />a bundle that carries it must retain it. A switch without a<br />SwitchArtifact that declares every retained slot is held back. |  | MaxItems: 3 <br />items:Enum: [AgentCertificate AgentKey AgentCA] <br /> |
| `batchSize` _integer_ | BatchSize is the largest number of switches released together. | 1 | Maximum: 500 <br />Minimum: 1 <br /> |
| `stages` _[SwitchArtifactRolloutStage](#switchartifactrolloutstage) array_ | Stages orders the rollout. Every switch of a stage is updated before<br />any switch of a later stage; switches no stage selects come last.<br />Within a stage, switches are released in name order. |  | MaxItems: 16 <br /> |
| `spineSelector` _[LabelSelector](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#labelselector-v1-meta)_ | SpineSelector selects the spines among all Switches, selected by this<br />rollout or not. It is required and must not be empty: an empty<br />selector matches every Switch. For a fabric without spines, select a<br />label no Switch carries, for example<br />matchLabels: \{sonic.k8c.io/no-spines: "true"\}. A switch is taken as a<br />spine when the spineSelector of any SwitchArtifactRollout in the<br />cluster matches it, so that all rollouts agree, or when one of its<br />SwitchArtifacts carries sonic.k8c.io/artifact-spine=true. At most one<br />spine is released per batch, and none while a SwitchArtifact of another<br />spine, of any owner, has not been confirmed or rolled back. The two<br />members of an MLAG pair (from SwitchMLAG objects, and from the<br />sonic.k8c.io/artifact-mlag-group annotation) are handled the same way. |  |  |
| `pauseOnFailure` _boolean_ | PauseOnFailure pauses the rollout when a switch rolls back the<br />declaration it was released with, or its SwitchArtifact cannot be<br />written. Without it the failure is recorded and the rollout continues. | true |  |
| `progressDeadlineSeconds` _integer_ | ProgressDeadlineSeconds is how long a batch may take to be confirmed.<br />The switch-local supervisor rolls an unconfirmed candidate back five<br />minutes after it was staged, so the default leaves room for that. | 900 | Maximum: 86400 <br />Minimum: 60 <br /> |
| `paused` _boolean_ | Paused stops the release of further batches while it is true. A batch<br />that is already released still converges. |  |  |
| `resume` _string_ | Resume continues a rollout paused by a failure or the progress<br />deadline, and ends an abort, when it is set to a new value. |  | MaxLength: 63 <br /> |
| `abort` _string_ | Abort stops the rollout when it is set to a new value. Until it is<br />resumed no batch is released. Switches already released keep their<br />declaration. |  | MaxLength: 63 <br /> |


#### SwitchArtifactRolloutStage



SwitchArtifactRolloutStage selects the switches of one rollout stage.



_Appears in:_
- [SwitchArtifactRolloutSpec](#switchartifactrolloutspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  | MaxLength: 63 <br />MinLength: 1 <br />Pattern: `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` <br /> |
| `selector` _[LabelSelector](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#labelselector-v1-meta)_ | Selector selects the switches of this stage by label. A switch belongs<br />to the first stage whose selector matches it. |  |  |


#### SwitchArtifactRolloutStatus







_Appears in:_
- [SwitchArtifactRollout](#switchartifactrollout)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `observedGeneration` _integer_ |  |  |  |
| `revision` _string_ | Revision is a digest of spec.template. |  |  |
| `phase` _string_ | Phase is Progressing, Paused, Aborted, Degraded or Complete. |  |  |
| `reason` _string_ |  |  |  |
| `message` _string_ |  |  |  |
| `batch` _[SwitchArtifactRolloutRelease](#switchartifactrolloutrelease) array_ | Batch lists the switches of the current batch. A switch leaves it when<br />its SwitchArtifact is confirmed, rolled back, or the progress deadline<br />passes. |  | MaxItems: 500 <br /> |
| `batchNumber` _integer_ |  |  |  |
| `batchStartedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#time-v1-meta)_ |  |  |  |
| `pendingSwitches` _integer_ | PendingSwitches counts the selected switches whose SwitchArtifact does<br />not declare the current revision yet. |  |  |
| `updatedSwitches` _integer_ | UpdatedSwitches counts the selected switches that confirmed the current<br />revision. |  |  |
| `failed` _[SwitchArtifactRolloutRelease](#switchartifactrolloutrelease) array_ | Failed lists switches that rolled back the revision they were released<br />with, or whose SwitchArtifact could not be written. It is also the<br />record of failures already reported: a failure listed here does not<br />pause the rollout again. |  | MaxItems: 500 <br /> |
| `stalled` _[SwitchArtifactRolloutRelease](#switchartifactrolloutrelease) array_ | Stalled lists released switches the rollout no longer waits for (past<br />the progress deadline, or taken out of the batch by a resume or an<br />abort) until they are confirmed or roll back. |  | MaxItems: 500 <br /> |
| `aborted` _boolean_ |  |  |  |
| `observedResume` _string_ |  |  |  |
| `observedAbort` _string_ |  |  |  |


#### SwitchArtifactSpec







_Appears in:_
- [SwitchArtifact](#switchartifact)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `bootstrap` _[ArtifactBootstrapSpec](#artifactbootstrapspec)_ |  |  |  |
| `bootstrapMigrationFrom` _string_ | BootstrapMigrationFrom explicitly approves replacing the bootstrap<br />supervisor and policy. It must equal the policySHA256 being replaced;<br />hostRecovery and unitSHA256 must stay unchanged. The switch still rejects<br />the new identity until its recorded bootstrap owner is migrated. |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `retireLegacyHook` _boolean_ | Retire the existing legacy site hook only after full site content health and<br />protected persistence are proven by the confirming controller connection. |  |  |
| `activation` _string_ |  | AgentRestart | Enum: [AgentRestart PlatformNextBoot] <br /> |
| `switchName` _string_ |  |  | MinLength: 1 <br /> |
| `baseline` _string_ | Baseline must match the independently installed supervisor policy. |  | MinLength: 1 <br /> |
| `managementPolicy` _string_ |  | Observe | Enum: [Observe Manage] <br /> |
| `files` _[ArtifactFile](#artifactfile) array_ |  |  | MaxItems: 64 <br />MinItems: 1 <br /> |
| `agent` _[ArtifactAgentOptions](#artifactagentoptions)_ |  |  |  |


#### SwitchArtifactStatus







_Appears in:_
- [SwitchArtifact](#switchartifact)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `recoveryReason` _string_ |  |  |  |
| `observedGeneration` _integer_ |  |  |  |
| `configurationVerified` _boolean_ |  |  |  |
| `runtimeVerified` _boolean_ |  |  |  |
| `persistenceVerified` _boolean_ |  |  |  |
| `recoveryPhase` _string_ |  |  |  |
| `target` _string_ | Target binds UID, endpoint and credential reference across retries. |  |  |
| `identity` _string_ |  |  |  |
| `confirmedGeneration` _integer_ | ConfirmedGeneration is the generation whose declaration the switch last<br />confirmed. A later generation with identical content (for example only a<br />managementPolicy change) is converged without staging again. |  |  |
| `rolledBackGeneration` _integer_ | RolledBackGeneration is the generation whose declaration the switch<br />last rolled back: it reported phase RolledBack for exactly the<br />identity of that generation. The controller does not stage it again. |  |  |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#condition-v1-meta) array_ |  |  |  |


#### SwitchArtifactTemplateSpec



SwitchArtifactTemplateSpec is a SwitchArtifact spec without the switch.
The rollout writes it, with spec.switchName set, to the SwitchArtifact of
each switch it releases.



_Appears in:_
- [SwitchArtifactRolloutSpec](#switchartifactrolloutspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `bootstrap` _[ArtifactBootstrapSpec](#artifactbootstrapspec)_ |  |  |  |
| `bootstrapMigrationFrom` _string_ | BootstrapMigrationFrom is written to each SwitchArtifact as<br />spec.bootstrapMigrationFrom. The SwitchArtifact's own rules apply: a<br />SwitchArtifact whose bootstrap would change without it is refused by the<br />API server, and the rollout records that switch as failed. |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `retireLegacyHook` _boolean_ |  |  |  |
| `activation` _string_ |  | AgentRestart | Enum: [AgentRestart PlatformNextBoot] <br /> |
| `baseline` _string_ |  |  | MinLength: 1 <br /> |
| `managementPolicy` _string_ |  | Observe | Enum: [Observe Manage] <br /> |
| `files` _[ArtifactFile](#artifactfile) array_ |  |  | MaxItems: 64 <br />MinItems: 1 <br /> |
| `agent` _[ArtifactAgentOptions](#artifactagentoptions)_ |  |  |  |


#### SwitchBGP









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchBGP` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchBGPSpec](#switchbgpspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchBGPPeer









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchBGPPeer` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchBGPPeerSpec](#switchbgppeerspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchBGPPeerSpec







_Appears in:_
- [SwitchBGPPeer](#switchbgppeer)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `vrf` _[NetworkVRFName](#networkvrfname)_ |  | default | MaxLength: 15 <br />Pattern: `^(default\|Vrf[A-Za-z0-9_-]\{1,12\})$` <br /> |
| `address` _[NetworkIP](#networkip)_ |  |  | MaxLength: 45 <br /> |
| `remoteASN` _integer_ |  |  | Format: int64 <br />Maximum: 4.294967295e+09 <br />Minimum: 1 <br /> |
| `localAddress` _[NetworkIP](#networkip)_ |  |  | MaxLength: 45 <br /> |
| `addressFamilies` _string array_ |  |  | MaxItems: 2 <br />MinItems: 1 <br />items:Enum: [ipv4Unicast ipv6Unicast] <br /> |
| `adminState` _[AdminState](#adminstate)_ |  | Down | Enum: [Up Down] <br /> |
| `maxPrefixes` _integer_ |  | 1000 | Format: int64 <br />Maximum: 4.294967295e+09 <br />Minimum: 1 <br /> |
| `importPrefixes` _[NetworkPrefix](#networkprefix) array_ | ImportPrefixes is the inbound allowlist: exactly these prefixes are<br />accepted from the peer. FRR discards every eBGP route without an inbound<br />policy, so an empty list accepts nothing. Removal is not supported. |  | MaxItems: 256 <br />MaxLength: 49 <br /> |


#### SwitchBGPSpec







_Appears in:_
- [SwitchBGP](#switchbgp)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `mode` _string_ | Mode selects the existing native backend; it never changes FRR mode.<br />Traditional supports the qualified peerless LeafRouter Loopback0 /32 contract. | Unified | Enum: [Unified Traditional] <br /> |
| `vrf` _[NetworkVRFName](#networkvrfname)_ |  | default | MaxLength: 15 <br />Pattern: `^(default\|Vrf[A-Za-z0-9_-]\{1,12\})$` <br /> |
| `localASN` _integer_ |  |  | Format: int64 <br />Maximum: 4.294967295e+09 <br />Minimum: 1 <br /> |
| `routerID` _string_ |  |  | MaxLength: 15 <br /> |
| `prefixes` _[NetworkPrefix](#networkprefix) array_ | Prefixes is an explicit allowlist; empty means no advertisements. | \{  \} | MaxItems: 256 <br />MaxLength: 49 <br /> |


#### SwitchBufferPG









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchBufferPG` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchBufferPGSpec](#switchbufferpgspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchBufferPGSpec



SwitchBufferPGSpec binds an ingress profile to an exact native PG selector.



_Appears in:_
- [SwitchBufferPG](#switchbufferpg)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `interfaceName` _string_ |  |  | MaxLength: 32 <br />Pattern: `^Ethernet(0\|[1-9][0-9]*)$` <br /> |
| `range` _string_ | Range is one index or an inclusive ascending range, e.g. 3-4. |  | MaxLength: 3 <br />Pattern: `^[0-7](-[0-7])?$` <br /> |
| `profile` _[BufferName](#buffername)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |


#### SwitchBufferPool









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchBufferPool` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchBufferPoolSpec](#switchbufferpoolspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchBufferPoolSpec



SwitchBufferPoolSpec owns explicitly declared BUFFER_POOL fields.



_Appears in:_
- [SwitchBufferPool](#switchbufferpool)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `name` _[BufferName](#buffername)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `type` _string_ |  |  | Enum: [ingress egress] <br /> |
| `mode` _string_ |  |  | Enum: [static dynamic] <br /> |
| `size` _integer_ | Size is the pool size in bytes. Actual capacity requires native qualification.<br />CEL retains the exact integer bound; OpenAPI maximum is float64 and rounds it. |  | Minimum: 1 <br /> |
| `xoff` _integer_ | Xoff is shared headroom in bytes. |  | Minimum: 0 <br /> |


#### SwitchBufferProfile









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchBufferProfile` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchBufferProfileSpec](#switchbufferprofilespec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchBufferProfileSpec



SwitchBufferProfileSpec owns BUFFER_PROFILE fields. Threshold mode must match the pool.



_Appears in:_
- [SwitchBufferProfile](#switchbufferprofile)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `name` _[BufferName](#buffername)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `pool` _[BufferName](#buffername)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `size` _integer_ | Size is reserved buffer bytes, including an explicit zero. |  | Minimum: 0 <br /> |
| `dynamicThreshold` _integer_ |  |  | Maximum: 7 <br />Minimum: -8 <br /> |
| `staticThreshold` _integer_ |  |  | Minimum: 0 <br /> |
| `xon` _integer_ |  |  | Minimum: 0 <br /> |
| `xoff` _integer_ |  |  | Minimum: 0 <br /> |
| `xonOffset` _integer_ |  |  | Minimum: 0 <br /> |


#### SwitchBufferQueue









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchBufferQueue` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchBufferQueueSpec](#switchbufferqueuespec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchBufferQueueSpec



SwitchBufferQueueSpec binds an egress profile to an exact native queue selector.



_Appears in:_
- [SwitchBufferQueue](#switchbufferqueue)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `interfaceName` _string_ |  |  | MaxLength: 32 <br />Pattern: `^Ethernet(0\|[1-9][0-9]*)$` <br /> |
| `range` _string_ | Range preserves the native selector. Actual queue limits require device evidence. |  | MaxLength: 7 <br />Pattern: `^(0\|[1-9][0-9]\{0,2\})(-(0\|[1-9][0-9]\{0,2\}))?$` <br /> |
| `profile` _[BufferName](#buffername)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |


#### SwitchCommand



SwitchCommand holds the one pending operator command of a switch. There is
one per switch, named after the switch, in the sonic-switches namespace,
with a controller owner reference to the Switch: the switch runs requests
only from a SwitchCommand controlled by its own Switch object, so that a
request left behind by a deleted Switch never reaches a new switch of the
same name.
Users write spec; the switch runs the request and writes status. RBAC on
this object decides who may run commands on the switch, and the API audit
log records who did.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchCommand` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchCommandSpec](#switchcommandspec)_ | spec holds the pending request. |  |  |
| `status` _[SwitchCommandStatus](#switchcommandstatus)_ | status is reported by the switch. |  |  |


#### SwitchCommandName

_Underlying type:_ _string_

SwitchCommandName is one command of the fixed allowlist. Each command maps
to a fixed read on the switch, or to a reboot; there is no shell and no
free-form command line.

_Validation:_
- Enum: [ShowVersion ShowInterfaces ShowInterface ShowPorts ShowBGPSummary ShowIPRoute Diff Reboot]

_Appears in:_
- [SwitchCommandRequest](#switchcommandrequest)
- [SwitchCommandStatus](#switchcommandstatus)

| Field | Description |
| --- | --- |
| `ShowVersion` | SwitchCommandShowVersion reports the device, platform and SONiC version.<br /> |
| `ShowInterfaces` | SwitchCommandShowInterfaces lists the interfaces and their state.<br /> |
| `ShowInterface` | SwitchCommandShowInterface reports one interface (spec.request.interface)<br />and its LLDP neighbor.<br /> |
| `ShowPorts` | SwitchCommandShowPorts lists the front panel ports.<br /> |
| `ShowBGPSummary` | SwitchCommandShowBGPSummary reports the BGP summary of every VRF.<br /> |
| `ShowIPRoute` | SwitchCommandShowIPRoute reports the IPv4 routing table of the default<br />VRF or of spec.request.vrf.<br /> |
| `Diff` | SwitchCommandDiff compares the switch's SwitchConfig, as the switchlet<br />translates it, with the running configuration of each entry.<br /> |
| `Reboot` | SwitchCommandReboot cold-reboots the switch. It is a write and runs only<br />if the switch's local write ceiling includes the group "reboot".<br /> |


#### SwitchCommandPhase

_Underlying type:_ _string_

SwitchCommandPhase is the state of the request named in status.requestID.

_Validation:_
- Enum: [Running Succeeded Failed Refused]

_Appears in:_
- [SwitchCommandStatus](#switchcommandstatus)

| Field | Description |
| --- | --- |
| `Running` | SwitchCommandRunning: the switch started the request.<br /> |
| `Succeeded` | SwitchCommandSucceeded: the request finished.<br /> |
| `Failed` | SwitchCommandFailed: the request ran and failed, timed out, or was<br />interrupted.<br /> |
| `Refused` | SwitchCommandRefused: the switch did not run the request.<br /> |


#### SwitchCommandRequest



SwitchCommandRequest is one operator command. A request is immutable: a new
command is a new request with a new id.



_Appears in:_
- [SwitchCommandSpec](#switchcommandspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `id` _string_ | ID identifies the request. The switch runs each id at most once and<br />reports it in status.requestID. For a Reboot the switch keeps a<br />durable record of the ids it started, until an hour after their<br />notAfter, and refuses an id it holds (reason AlreadyRun), also from a<br />re-created SwitchCommand or after other requests ran in between. |  | MaxLength: 63 <br />MinLength: 1 <br />Pattern: `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` <br /> |
| `command` _[SwitchCommandName](#switchcommandname)_ | Command is one command of the allowlist. |  | Enum: [ShowVersion ShowInterfaces ShowInterface ShowPorts ShowBGPSummary ShowIPRoute Diff Reboot] <br /> |
| `interface` _string_ | Interface is the interface of ShowInterface, for example Ethernet0,<br />PortChannel1, Vlan100, Loopback0 or Ethernet0.10. |  | MaxLength: 24 <br />Pattern: `^(Ethernet\|PortChannel\|Vlan\|Loopback\|Eth\|Po)[0-9]\{1,5\}(\.[0-9]\{1,4\})?$` <br /> |
| `vrf` _string_ | VRF selects the routing table of ShowIPRoute: default, mgmt or a VRF<br />whose name starts with Vrf. |  | MaxLength: 15 <br />Pattern: `^(default\|mgmt\|Vrf[A-Za-z0-9_-]\{1,12\})$` <br /> |
| `timeoutSeconds` _integer_ | TimeoutSeconds bounds the run of the command on the switch. | 30 | Maximum: 300 <br />Minimum: 1 <br /> |
| `issuedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#time-v1-meta)_ | IssuedAt is when the request was issued, on the issuer's clock. The<br />switch refuses a request issued more than its clock skew tolerance<br />(2m) in the future (reason NotYetValid). Set together with notAfter. |  |  |
| `notAfter` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#time-v1-meta)_ | NotAfter is the last time the switch may start the request: a request<br />the switch first sees later is refused (reason Expired) and never<br />runs. At most 1h after issuedAt. Required for Reboot; a request of<br />another command without it is valid until it is removed. |  |  |


#### SwitchCommandSpec



SwitchCommandSpec holds at most one pending request.



_Appears in:_
- [SwitchCommand](#switchcommand)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `request` _[SwitchCommandRequest](#switchcommandrequest)_ | Request is the pending request. Removing it does not stop a request the<br />switch already started. |  |  |


#### SwitchCommandStatus



SwitchCommandStatus is written by the switch.



_Appears in:_
- [SwitchCommand](#switchcommand)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `requestID` _string_ | RequestID is the id of the request this status describes. |  | MaxLength: 63 <br />Pattern: `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` <br /> |
| `command` _[SwitchCommandName](#switchcommandname)_ | Command is the command of that request. |  | Enum: [ShowVersion ShowInterfaces ShowInterface ShowPorts ShowBGPSummary ShowIPRoute Diff Reboot] <br /> |
| `phase` _[SwitchCommandPhase](#switchcommandphase)_ | Phase is the request's state. |  | Enum: [Running Succeeded Failed Refused] <br /> |
| `reason` _string_ | Reason is a CamelCase reason for the phase. |  | MaxLength: 64 <br />Pattern: `^[A-Za-z][A-Za-z0-9]*$` <br /> |
| `message` _string_ | Message explains the phase. |  | MaxLength: 4096 <br /> |
| `startTime` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#time-v1-meta)_ | StartTime is when the switch started the request. |  |  |
| `completionTime` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#time-v1-meta)_ | CompletionTime is when the request finished, failed or was refused. |  |  |
| `output` _string_ | Output is the command's output, cut at the switch's output limit. |  | MaxLength: 262144 <br /> |
| `outputBytes` _integer_ | OutputBytes is the size of the whole output, also of the part that was<br />cut. |  |  |
| `outputTruncated` _boolean_ | OutputTruncated is true when the output was cut at the limit. |  |  |
| `executedBy` _string_ | ExecutedBy is the identity of the switch that ran the request,<br />switch:<name>:<tag>:<generation>. |  | MaxLength: 320 <br />Pattern: `^[!-~]*$` <br /> |
| `bootID` _string_ | BootID is the switch's kernel boot ID when it started the request. A<br />Reboot found Running after the switchlet restarted is reported as<br />Rebooted only if the switch now runs in another boot. |  | MaxLength: 64 <br />Pattern: `^[A-Za-z0-9-]*$` <br /> |


#### SwitchConfig



SwitchConfig is the compiled configuration of one switch. There is one per
switch, named after the switch, in the sonic-switches namespace. It is
written by the compiler only; metadata.generation is its version.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchConfig` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchConfigSpec](#switchconfigspec)_ | spec is the desired configuration of the switch. |  |  |
| `status` _[SwitchConfigStatus](#switchconfigstatus)_ | status is reported by the switch. |  |  |


#### SwitchConfigACLTable



SwitchConfigACLTable is an ACL table, its rules and its bindings. Rule
priorities must be unique; the compiler checks this.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _[TrafficPolicyName](#trafficpolicyname)_ |  |  | MaxLength: 64 <br />Pattern: `^[A-Za-z][A-Za-z0-9_-]\{0,63\}$` <br /> |
| `family` _string_ |  |  | Enum: [IPv4 IPv6] <br /> |
| `stage` _string_ |  |  | Enum: [Ingress Egress] <br /> |
| `defaultAction` _[ACLAction](#aclaction)_ | DefaultAction is the action of the priority-1 catchall rule. |  | Enum: [Permit Drop] <br /> |
| `rules` _[ACLRule](#aclrule) array_ |  |  | MaxItems: 2048 <br /> |
| `interfaces` _string array_ | Interfaces the table is bound to. |  | MaxItems: 512 <br />items:MaxLength: 32 <br />items:Pattern: ^(Ethernet(0\|[1-9][0-9]*)\|PortChannel(0\|[1-9][0-9]\{0,3\}))$ <br /> |


#### SwitchConfigBGP



SwitchConfigBGP declares the BGP instance of one VRF.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `vrf` _[NetworkVRFName](#networkvrfname)_ |  |  | MaxLength: 15 <br />Pattern: `^(default\|Vrf[A-Za-z0-9_-]\{1,12\})$` <br /> |
| `localASN` _integer_ |  |  | Format: int64 <br />Maximum: 4.294967295e+09 <br />Minimum: 1 <br /> |
| `routerID` _string_ |  |  | MaxLength: 15 <br /> |
| `prefixes` _[NetworkPrefix](#networkprefix) array_ | Prefixes is the advertisement allowlist; empty advertises nothing. |  | MaxItems: 256 <br />MaxLength: 49 <br /> |


#### SwitchConfigBGPPeer



SwitchConfigBGPPeer declares one BGP neighbor.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `vrf` _[NetworkVRFName](#networkvrfname)_ |  |  | MaxLength: 15 <br />Pattern: `^(default\|Vrf[A-Za-z0-9_-]\{1,12\})$` <br /> |
| `address` _[NetworkIP](#networkip)_ |  |  | MaxLength: 45 <br /> |
| `remoteASN` _integer_ |  |  | Format: int64 <br />Maximum: 4.294967295e+09 <br />Minimum: 1 <br /> |
| `localAddress` _[NetworkIP](#networkip)_ |  |  | MaxLength: 45 <br /> |
| `addressFamilies` _string array_ | AddressFamilies lists the unicast families. EVPN is set in evpnPeers. |  | MaxItems: 2 <br />items:Enum: [ipv4Unicast ipv6Unicast] <br /> |
| `adminState` _[AdminState](#adminstate)_ |  |  | Enum: [Up Down] <br /> |
| `maxPrefixes` _integer_ |  |  | Format: int64 <br />Maximum: 4.294967295e+09 <br />Minimum: 1 <br /> |
| `importPrefixes` _[NetworkPrefix](#networkprefix) array_ | ImportPrefixes is the inbound allowlist; empty accepts nothing. |  | MaxItems: 256 <br />MaxLength: 49 <br /> |
| `passwordSecretKey` _[SwitchSecretKey](#switchsecretkey)_ | PasswordSecretKey refers to the session password in the switch's Secret. |  | MaxLength: 253 <br />MinLength: 1 <br />Pattern: `^[-._a-zA-Z0-9]+$` <br /> |


#### SwitchConfigBreakout



SwitchConfigBreakout sets the layout of one parent port.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `port` _string_ |  |  | MaxLength: 32 <br />Pattern: `^Ethernet(0\|[1-9][0-9]*)$` <br /> |
| `mode` _string_ | Mode is a breakout mode supported by the switch profile, e.g. 4x25G. |  | MaxLength: 128 <br />MinLength: 1 <br /> |
| `childAdminState` _[AdminState](#adminstate)_ | ChildAdminState is the admin state given to child ports this breakout<br />creates. Child ports that already exist keep their state. |  | Enum: [Up Down] <br /> |


#### SwitchConfigBufferPool



SwitchConfigBufferPool is one buffer pool. Sizes are in bytes.



_Appears in:_
- [SwitchConfigBuffers](#switchconfigbuffers)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _[BufferName](#buffername)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `type` _string_ |  |  | Enum: [ingress egress] <br /> |
| `mode` _string_ |  |  | Enum: [static dynamic] <br /> |
| `size` _integer_ |  |  | Format: int64 <br />Minimum: 1 <br /> |
| `xoff` _integer_ | Xoff is shared headroom. |  | Format: int64 <br />Minimum: 0 <br /> |


#### SwitchConfigBufferProfile



SwitchConfigBufferProfile is one buffer profile. Sizes are in bytes.



_Appears in:_
- [SwitchConfigBuffers](#switchconfigbuffers)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _[BufferName](#buffername)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `pool` _[BufferName](#buffername)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `size` _integer_ | Size is reserved buffer, including an explicit zero. |  | Format: int64 <br />Minimum: 0 <br /> |
| `dynamicThreshold` _integer_ |  |  | Maximum: 7 <br />Minimum: -8 <br /> |
| `staticThreshold` _integer_ |  |  | Format: int64 <br />Minimum: 0 <br /> |
| `xon` _integer_ |  |  | Format: int64 <br />Minimum: 0 <br /> |
| `xoff` _integer_ |  |  | Format: int64 <br />Minimum: 0 <br /> |
| `xonOffset` _integer_ |  |  | Format: int64 <br />Minimum: 0 <br /> |


#### SwitchConfigBuffers



SwitchConfigBuffers declares buffer pools and profiles.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `pools` _[SwitchConfigBufferPool](#switchconfigbufferpool) array_ |  |  | MaxItems: 16 <br /> |
| `profiles` _[SwitchConfigBufferProfile](#switchconfigbufferprofile) array_ |  |  | MaxItems: 64 <br /> |


#### SwitchConfigDHCPRelay



SwitchConfigDHCPRelay relays DHCP requests from a VLAN interface.



_Appears in:_
- [SwitchConfigVLAN](#switchconfigvlan)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `ipv4Servers` _string array_ |  |  | MaxItems: 16 <br />items:MaxLength: 15 <br /> |
| `ipv6Servers` _string array_ |  |  | MaxItems: 16 <br />items:MaxLength: 45 <br /> |


#### SwitchConfigDriverStatus



SwitchConfigDriverStatus describes the driver that applies the config.



_Appears in:_
- [SwitchConfigStatus](#switchconfigstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | Name is the driver name, such as sonic-community. |  |  |
| `version` _string_ | Version is the driver version. |  |  |
| `capabilities` _string array_ | Capabilities lists the driver's capabilities, such as evpn-l2vni. |  |  |


#### SwitchConfigEVPNPeer



SwitchConfigEVPNPeer enables the EVPN address family on a BGP neighbor of
the default VRF, which must also be listed in bgpPeers.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `address` _[NetworkIP](#networkip)_ |  |  | MaxLength: 45 <br /> |
| `localAddress` _[NetworkIP](#networkip)_ |  |  | MaxLength: 45 <br /> |
| `role` _string_ | Role distinguishes local VTEP participation from spine transit. |  | Enum: [Leaf Transit] <br /> |
| `adminState` _[AdminState](#adminstate)_ |  |  | Enum: [Up Down] <br /> |
| `importRouteTargets` _[RouteIdentifier](#routeidentifier) array_ |  |  | MaxItems: 16 <br />MaxLength: 21 <br />Pattern: `^((0\|[1-9][0-9]\{0,9\})\|([0-9]\{1,3\}\.)\{3\}[0-9]\{1,3\}):(0\|[1-9][0-9]\{0,9\})$` <br /> |
| `exportRouteTargets` _[RouteIdentifier](#routeidentifier) array_ |  |  | MaxItems: 16 <br />MaxLength: 21 <br />Pattern: `^((0\|[1-9][0-9]\{0,9\})\|([0-9]\{1,3\}\.)\{3\}[0-9]\{1,3\}):(0\|[1-9][0-9]\{0,9\})$` <br /> |


#### SwitchConfigL2VNI



SwitchConfigL2VNI maps a VLAN to an L2VNI with explicit EVPN route policy.



_Appears in:_
- [SwitchConfigVLAN](#switchconfigvlan)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `vni` _integer_ |  |  | Maximum: 1.6777215e+07 <br />Minimum: 1 <br /> |
| `routeDistinguisher` _[RouteIdentifier](#routeidentifier)_ |  |  | MaxLength: 21 <br />Pattern: `^((0\|[1-9][0-9]\{0,9\})\|([0-9]\{1,3\}\.)\{3\}[0-9]\{1,3\}):(0\|[1-9][0-9]\{0,9\})$` <br /> |
| `importRouteTargets` _[RouteIdentifier](#routeidentifier) array_ |  |  | MaxItems: 8 <br />MaxLength: 21 <br />MinItems: 1 <br />Pattern: `^((0\|[1-9][0-9]\{0,9\})\|([0-9]\{1,3\}\.)\{3\}[0-9]\{1,3\}):(0\|[1-9][0-9]\{0,9\})$` <br /> |
| `exportRouteTargets` _[RouteIdentifier](#routeidentifier) array_ |  |  | MaxItems: 8 <br />MaxLength: 21 <br />MinItems: 1 <br />Pattern: `^((0\|[1-9][0-9]\{0,9\})\|([0-9]\{1,3\}\.)\{3\}[0-9]\{1,3\}):(0\|[1-9][0-9]\{0,9\})$` <br /> |
| `advertise` _boolean_ | Advertise includes this VNI in EVPN advertisement when vxlan.evpnAdminState is Up. |  |  |


#### SwitchConfigL3Interface



SwitchConfigL3Interface binds an interface to a VRF and assigns addresses.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  | MaxLength: 32 <br />Pattern: `^(Ethernet(0\|[1-9][0-9]*)\|PortChannel(0\|[1-9][0-9]\{0,3\})\|Vlan[1-9][0-9]\{0,3\}\|Loopback(0\|[1-9][0-9]\{0,3\}))$` <br /> |
| `vrf` _[NetworkVRFName](#networkvrfname)_ |  |  | MaxLength: 15 <br />Pattern: `^(default\|Vrf[A-Za-z0-9_-]\{1,12\})$` <br /> |
| `addresses` _[NetworkInterfaceAddress](#networkinterfaceaddress) array_ | Addresses keep their host bits. |  | MaxItems: 64 <br />MaxLength: 49 <br /> |


#### SwitchConfigMLAG



SwitchConfigMLAG configures the MLAG domain.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `domainID` _integer_ |  |  | Maximum: 4095 <br />Minimum: 1 <br /> |
| `localAddress` _[RedundancyIPv4](#redundancyipv4)_ |  |  | MaxLength: 15 <br /> |
| `peerAddress` _[RedundancyIPv4](#redundancyipv4)_ |  |  | MaxLength: 15 <br /> |
| `peerLink` _[MLAGPortChannel](#mlagportchannel)_ |  |  | MaxLength: 32 <br />Pattern: `^PortChannel(0\|[1-9][0-9]\{0,3\})$` <br /> |
| `members` _[MLAGPortChannel](#mlagportchannel) array_ |  |  | MaxItems: 256 <br />MaxLength: 32 <br />MinItems: 1 <br />Pattern: `^PortChannel(0\|[1-9][0-9]\{0,3\})$` <br /> |
| `keepaliveInterval` _integer_ | KeepaliveInterval is in seconds. |  | Maximum: 60 <br />Minimum: 1 <br /> |
| `sessionTimeout` _integer_ | SessionTimeout is in seconds. |  | Maximum: 3600 <br />Minimum: 2 <br /> |


#### SwitchConfigManagement



SwitchConfigManagement configures the out-of-band management interface.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `interface` _string_ |  |  | Enum: [eth0] <br /> |
| `addresses` _[ManagementAddress](#managementaddress) array_ |  |  | MaxItems: 8 <br />MinItems: 1 <br /> |
| `mac` _string_ | MAC overrides the management interface MAC only. |  | Pattern: `^([0-9a-f]\{2\}:)\{5\}[0-9a-f]\{2\}$` <br /> |
| `rollbackSeconds` _integer_ | RollbackSeconds is the commit-confirm deadline of a management change:<br />the switch rolls the change back unless it is confirmed in time. |  | Maximum: 600 <br />Minimum: 30 <br /> |


#### SwitchConfigObservedTable



SwitchConfigObservedTable marks a whole table, or some of its keys, observed.



_Appears in:_
- [SwitchConfigOwnership](#switchconfigownership)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `table` _[OwnershipTable](#ownershiptable)_ |  |  | MaxLength: 64 <br />MinLength: 1 <br />Pattern: `^[A-Z][A-Z0-9_]*$` <br /> |
| `keys` _[OwnershipKey](#ownershipkey) array_ | Keys limits the observation to these keys. Empty means the whole table. |  | MaxItems: 4096 <br />MaxLength: 256 <br />MinLength: 1 <br />Pattern: `^[^\s]+$` <br /> |


#### SwitchConfigOwnership



SwitchConfigOwnership lists the exceptions to implied ownership. Tables and
keys are in the driver's native key space because they also name foreign
configuration that the model does not describe.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `observed` _[SwitchConfigObservedTable](#switchconfigobservedtable) array_ | Observed tables and keys are reported, never changed. |  | MaxItems: 128 <br /> |
| `shared` _[SwitchConfigSharedKey](#switchconfigsharedkey) array_ | Shared keys are owned only in the listed fields; all other fields of the<br />key are foreign. |  | MaxItems: 4096 <br /> |


#### SwitchConfigPort



SwitchConfigPort configures one front-panel Ethernet interface.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | Name is the canonical native interface name. |  | MaxLength: 32 <br />Pattern: `^Ethernet(0\|[1-9][0-9]*)$` <br /> |
| `adminState` _[AdminState](#adminstate)_ |  |  | Enum: [Up Down] <br /> |
| `speed` _integer_ | Speed is in Mbit/s and must be supported by the switch profile. |  | Maximum: 1.6e+06 <br />Minimum: 1 <br /> |
| `mtu` _integer_ |  |  | Maximum: 9216 <br />Minimum: 1280 <br /> |
| `fec` _string_ |  |  | Enum: [none rs fc] <br /> |
| `vlans` _[SwitchConfigVLANMembership](#switchconfigvlanmembership)_ | VLANs is the port's VLAN membership. A port that is a port channel<br />member or an L3 interface has none. |  |  |
| `qos` _[SwitchConfigPortQoS](#switchconfigportqos)_ | QoS binds classification maps and queue schedulers. |  |  |
| `buffers` _[SwitchConfigPortBuffers](#switchconfigportbuffers)_ | Buffers binds buffer profiles to priority groups and queues. |  |  |


#### SwitchConfigPortBuffers



SwitchConfigPortBuffers binds buffer profiles on one port.



_Appears in:_
- [SwitchConfigPort](#switchconfigport)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `priorityGroups` _[SwitchConfigPriorityGroupBuffer](#switchconfigprioritygroupbuffer) array_ | PriorityGroups binds ingress profiles to priority groups. |  | MaxItems: 8 <br /> |
| `queues` _[SwitchConfigQueueBuffer](#switchconfigqueuebuffer) array_ | Queues binds egress profiles to queues. |  | MaxItems: 16 <br /> |


#### SwitchConfigPortChannel



SwitchConfigPortChannel configures one LACP link aggregation group.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  | MaxLength: 15 <br />Pattern: `^PortChannel(0\|[1-9][0-9]\{0,3\})$` <br /> |
| `members` _string array_ |  |  | MaxItems: 64 <br />MinItems: 1 <br />items:MaxLength: 32 <br />items:Pattern: ^Ethernet(0\|[1-9][0-9]*)$ <br /> |
| `minLinks` _integer_ |  |  | Maximum: 64 <br />Minimum: 1 <br /> |
| `lacpMode` _string_ |  |  | Enum: [active] <br /> |
| `fastRate` _boolean_ |  |  |  |
| `mtu` _integer_ |  |  | Maximum: 9216 <br />Minimum: 1280 <br /> |
| `adminState` _[AdminState](#adminstate)_ |  |  | Enum: [Up Down] <br /> |
| `vlans` _[SwitchConfigVLANMembership](#switchconfigvlanmembership)_ | VLANs is the port channel's VLAN membership. |  |  |


#### SwitchConfigPortQoS



SwitchConfigPortQoS binds maps and schedulers to one port.



_Appears in:_
- [SwitchConfigPort](#switchconfigport)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `dscpToTC` _[QoSPolicyName](#qospolicyname)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `dot1pToTC` _[QoSPolicyName](#qospolicyname)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `tcToQueue` _[QoSPolicyName](#qospolicyname)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `tcToPriorityGroup` _[QoSPolicyName](#qospolicyname)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `queues` _[QoSQueueBinding](#qosqueuebinding) array_ |  |  | MaxItems: 16 <br /> |


#### SwitchConfigPriorityGroupBuffer



SwitchConfigPriorityGroupBuffer binds a profile to a priority group range.



_Appears in:_
- [SwitchConfigPortBuffers](#switchconfigportbuffers)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `range` _string_ | Range is one index or an inclusive ascending range, e.g. 3-4. |  | MaxLength: 3 <br />Pattern: `^[0-7](-[0-7])?$` <br /> |
| `profile` _[BufferName](#buffername)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |


#### SwitchConfigQoS



SwitchConfigQoS declares classification maps and schedulers.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `maps` _[SwitchConfigQoSMap](#switchconfigqosmap) array_ |  |  | MaxItems: 64 <br /> |
| `schedulers` _[SwitchConfigScheduler](#switchconfigscheduler) array_ |  |  | MaxItems: 64 <br /> |


#### SwitchConfigQoSMap



SwitchConfigQoSMap is one classification or queue map.



_Appears in:_
- [SwitchConfigQoS](#switchconfigqos)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _[QoSPolicyName](#qospolicyname)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `type` _string_ |  |  | Enum: [DSCPToTC Dot1pToTC TCToQueue TCToPriorityGroup] <br /> |
| `entries` _[QoSMapEntry](#qosmapentry) array_ |  |  | MaxItems: 64 <br />MinItems: 1 <br /> |


#### SwitchConfigQueueBuffer



SwitchConfigQueueBuffer binds a profile to a queue range.



_Appears in:_
- [SwitchConfigPortBuffers](#switchconfigportbuffers)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `range` _string_ | Range is one index or an inclusive ascending range, e.g. 0-2. |  | MaxLength: 7 <br />Pattern: `^(0\|[1-9][0-9]\{0,2\})(-(0\|[1-9][0-9]\{0,2\}))?$` <br /> |
| `profile` _[BufferName](#buffername)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |


#### SwitchConfigSNMP



SwitchConfigSNMP configures the read-only SNMP agent. Secrets are referenced
by key in the switch's own Secret.



_Appears in:_
- [SwitchConfigSystem](#switchconfigsystem)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `location` _string_ |  |  | MaxLength: 256 <br /> |
| `contact` _string_ |  |  | MaxLength: 256 <br /> |
| `communitySecretKey` _[SwitchSecretKey](#switchsecretkey)_ | CommunitySecretKey supplies the sole read-only community. Omission<br />declares no communities. |  | MaxLength: 253 <br />MinLength: 1 <br />Pattern: `^[-._a-zA-Z0-9]+$` <br /> |
| `users` _[SwitchConfigSNMPUser](#switchconfigsnmpuser) array_ | Users is the complete set of read-only SNMPv3 USM users. |  | MaxItems: 8 <br /> |


#### SwitchConfigSNMPUser



SwitchConfigSNMPUser is a read-only SNMPv3 user.



_Appears in:_
- [SwitchConfigSNMP](#switchconfigsnmp)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  | MaxLength: 32 <br />MinLength: 4 <br />Pattern: `^[A-Za-z0-9._-]+$` <br /> |
| `securityLevel` _string_ |  |  | Enum: [authNoPriv authPriv] <br /> |
| `authProtocol` _string_ |  |  | Enum: [SHA] <br /> |
| `authPasswordSecretKey` _[SwitchSecretKey](#switchsecretkey)_ |  |  | MaxLength: 253 <br />MinLength: 1 <br />Pattern: `^[-._a-zA-Z0-9]+$` <br /> |
| `privProtocol` _string_ |  |  | Enum: [AES] <br /> |
| `privPasswordSecretKey` _[SwitchSecretKey](#switchsecretkey)_ |  |  | MaxLength: 253 <br />MinLength: 1 <br />Pattern: `^[-._a-zA-Z0-9]+$` <br /> |


#### SwitchConfigScheduler



SwitchConfigScheduler configures scheduling and optional shaping. Rates and
bursts are bytes or packets per second according to meterType.



_Appears in:_
- [SwitchConfigQoS](#switchconfigqos)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _[QoSPolicyName](#qospolicyname)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `algorithm` _string_ |  |  | Enum: [STRICT WRR DWRR] <br /> |
| `weight` _integer_ |  |  | Maximum: 100 <br />Minimum: 1 <br /> |
| `meterType` _string_ |  |  | Enum: [Bytes Packets] <br /> |
| `committedRate` _integer_ |  |  | Format: int64 <br />Minimum: 1 <br /> |
| `peakRate` _integer_ |  |  | Format: int64 <br />Minimum: 1 <br /> |
| `committedBurst` _integer_ |  |  | Format: int64 <br />Minimum: 1 <br /> |
| `peakBurst` _integer_ |  |  | Format: int64 <br />Minimum: 1 <br /> |


#### SwitchConfigSharedKey



SwitchConfigSharedKey lists the owned fields of a key shared with foreign
configuration.



_Appears in:_
- [SwitchConfigOwnership](#switchconfigownership)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `table` _[OwnershipTable](#ownershiptable)_ |  |  | MaxLength: 64 <br />MinLength: 1 <br />Pattern: `^[A-Z][A-Z0-9_]*$` <br /> |
| `key` _[OwnershipKey](#ownershipkey)_ |  |  | MaxLength: 256 <br />MinLength: 1 <br />Pattern: `^[^\s]+$` <br /> |
| `fields` _string array_ | Fields are the owned fields, such as mtu. |  | MaxItems: 64 <br />MinItems: 1 <br />items:MaxLength: 64 <br />items:Pattern: ^[A-Za-z0-9_.@-]+$ <br /> |


#### SwitchConfigSpec



SwitchConfigSpec is the vendor-neutral model of a whole switch, compiled from
the device resources. Every key present in the spec is owned by the operator;
spec.ownership lists only observed keys and shared fields.

An optional field that is omitted is not written by the switch. It does not
reset the native value.



_Appears in:_
- [SwitchConfig](#switchconfig)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `schemaVersion` _integer_ | SchemaVersion is the version of this spec's schema, set by the compiler. |  | Minimum: 1 <br /> |
| `system` _[SwitchConfigSystem](#switchconfigsystem)_ | System holds host-level settings. |  |  |
| `management` _[SwitchConfigManagement](#switchconfigmanagement)_ | Management configures the out-of-band management interface. |  |  |
| `breakouts` _[SwitchConfigBreakout](#switchconfigbreakout) array_ | Breakouts set the layout of parent ports. They are applied before Ports. |  | MaxItems: 256 <br /> |
| `ports` _[SwitchConfigPort](#switchconfigport) array_ | Ports configures front-panel Ethernet interfaces. |  | MaxItems: 512 <br /> |
| `portChannels` _[SwitchConfigPortChannel](#switchconfigportchannel) array_ | PortChannels configures LACP link aggregation groups. |  | MaxItems: 512 <br /> |
| `vlans` _[SwitchConfigVLAN](#switchconfigvlan) array_ | VLANs declares the VLANs on the switch. Membership is set per port and<br />port channel, as VLAN ranges. |  | MaxItems: 4094 <br /> |
| `vrfs` _[SwitchConfigVRF](#switchconfigvrf) array_ | VRFs declares the non-default VRFs. |  | MaxItems: 512 <br /> |
| `l3Interfaces` _[SwitchConfigL3Interface](#switchconfigl3interface) array_ | L3Interfaces binds Ethernet, PortChannel, VLAN and Loopback interfaces to<br />a VRF and assigns addresses. |  | MaxItems: 2048 <br /> |
| `staticRoutes` _[SwitchConfigStaticRoute](#switchconfigstaticroute) array_ | StaticRoutes declares static routes per VRF. |  | MaxItems: 2048 <br /> |
| `bgp` _[SwitchConfigBGP](#switchconfigbgp) array_ | BGP declares one BGP instance per VRF. |  | MaxItems: 256 <br /> |
| `bgpPeers` _[SwitchConfigBGPPeer](#switchconfigbgppeer) array_ | BGPPeers declares BGP neighbors. Each refers to the BGP instance of its VRF. |  | MaxItems: 512 <br /> |
| `vxlan` _[SwitchConfigVXLAN](#switchconfigvxlan)_ | VXLAN configures the local VTEP and global EVPN advertisement. |  |  |
| `evpnPeers` _[SwitchConfigEVPNPeer](#switchconfigevpnpeer) array_ | EVPNPeers enables the L2VPN EVPN address family on BGP neighbors of the<br />default VRF. |  | MaxItems: 256 <br /> |
| `mlag` _[SwitchConfigMLAG](#switchconfigmlag)_ | MLAG configures the multi-chassis LAG domain shared with one peer switch. |  |  |
| `aclTables` _[SwitchConfigACLTable](#switchconfigacltable) array_ | ACLTables declares access control tables and the interfaces they are<br />bound to. |  | MaxItems: 64 <br /> |
| `qos` _[SwitchConfigQoS](#switchconfigqos)_ | QoS declares classification maps and schedulers. Ports bind them. |  |  |
| `buffers` _[SwitchConfigBuffers](#switchconfigbuffers)_ | Buffers declares buffer pools and profiles. Ports bind profiles. |  |  |
| `ownership` _[SwitchConfigOwnership](#switchconfigownership)_ | Ownership lists the keys that are observed rather than owned, and the<br />owned fields of keys shared with foreign configuration. Every other key<br />present in this spec is owned; anything else on the device is foreign. |  |  |


#### SwitchConfigStaticRoute



SwitchConfigStaticRoute declares one static route.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `vrf` _[NetworkVRFName](#networkvrfname)_ |  |  | MaxLength: 15 <br />Pattern: `^(default\|Vrf[A-Za-z0-9_-]\{1,12\})$` <br /> |
| `prefix` _[NetworkPrefix](#networkprefix)_ |  |  | MaxLength: 49 <br /> |
| `nextHops` _[StaticRouteNextHop](#staticroutenexthop) array_ |  |  | MaxItems: 64 <br />MinItems: 1 <br /> |


#### SwitchConfigStatus



SwitchConfigStatus is written by the switch. It carries generations,
conditions and slow-changing facts only; counters are exported as metrics
and the heartbeat is the switch's Lease.



_Appears in:_
- [SwitchConfig](#switchconfig)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `appliedGeneration` _integer_ | AppliedGeneration is the last generation that was applied, verified,<br />confirmed and persisted. The switch has converged when it equals<br />metadata.generation. |  |  |
| `attemptedGeneration` _integer_ | AttemptedGeneration is the generation the switch is applying or last<br />tried to apply. Writing it over a fresh connection confirms the apply.<br />The manager's push delivery (--deliver-switchconfig) raises it to N<br />only immediately before its first call for N that can change the<br />switch (ApplySwitchConfig), after the agent answered a read-only call<br />on the same connection, and persists it before that call goes out; it<br />also raises it when it finds N applied without a send. It never lowers<br />it. So attemptedGeneration >= N if and only if such a call for N may<br />have been issued (or N is applied): a round that provably sent nothing<br />(no connection, the agent did not answer the read-only call, the Switch<br />could not be read, the switch is blocked as not transactional) leaves<br />it unchanged, while a call the agent refused (it runs as switchlet, or<br />does not serve ApplySwitchConfig) or whose outcome is unknown counts. |  |  |
| `ownershipAcceptedGeneration` _integer_ | OwnershipAcceptedGeneration is the last generation whose ownership<br />claims the switch's agent accepted in a push delivery with<br />--switchconfig-ownership: it answered the delivery without a<br />generation error and did not report its ownership record lost. Only a<br />resend of the claims of a generation recorded here, after a manager<br />restart, may fail without an answer and leave the generation reported<br />applied. |  |  |
| `failedGeneration` _integer_ | FailedGeneration is the last generation that was rolled back or crashed<br />the switch twice. It is not retried until the generation changes. |  |  |
| `supportedSchemaVersions` _integer array_ | SupportedSchemaVersions lists the spec.schemaVersion values the switch<br />can apply. |  |  |
| `driver` _[SwitchConfigDriverStatus](#switchconfigdriverstatus)_ | Driver describes the driver and its capabilities. |  |  |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#condition-v1-meta) array_ | Conditions are Configured, Running and Persisted, each for<br />attemptedGeneration. |  |  |


#### SwitchConfigSystem



SwitchConfigSystem holds host-level settings.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `hostname` _string_ | Hostname is the switch's host name. |  | MaxLength: 253 <br />Pattern: `^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$` <br /> |
| `frrMode` _string_ | FRRMode is the routing configuration framework: Unified (frrcfgd) or<br />Traditional (bgpcfgd). |  | Enum: [Unified Traditional] <br /> |
| `ntp` _[SystemNTP](#systemntp)_ | NTP configures time synchronisation. |  |  |
| `snmp` _[SwitchConfigSNMP](#switchconfigsnmp)_ | SNMP configures the read-only SNMP agent. |  |  |


#### SwitchConfigVLAN



SwitchConfigVLAN declares one VLAN.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `id` _integer_ |  |  | Maximum: 4094 <br />Minimum: 1 <br /> |
| `l2vni` _[SwitchConfigL2VNI](#switchconfigl2vni)_ | L2VNI maps the VLAN to a VXLAN network identifier. |  |  |
| `dhcpRelay` _[SwitchConfigDHCPRelay](#switchconfigdhcprelay)_ | DHCPRelay relays DHCP from the VLAN interface. |  |  |


#### SwitchConfigVLANMembership



SwitchConfigVLANMembership is the VLAN membership of one port or port
channel. Tagged membership is stored as ranges, never one entry per VLAN.



_Appears in:_
- [SwitchConfigPort](#switchconfigport)
- [SwitchConfigPortChannel](#switchconfigportchannel)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `untagged` _integer_ | Untagged is the access or native VLAN. |  | Maximum: 4094 <br />Minimum: 1 <br /> |
| `tagged` _[VLANRange](#vlanrange) array_ | Tagged lists VLAN IDs and ranges carried tagged. |  | MaxItems: 256 <br />MaxLength: 9 <br />Pattern: `^(409[0-4]\|40[0-8][0-9]\|[1-3][0-9]\{3\}\|[1-9][0-9]\{0,2\})(-(409[0-4]\|40[0-8][0-9]\|[1-3][0-9]\{3\}\|[1-9][0-9]\{0,2\}))?$` <br /> |


#### SwitchConfigVRF



SwitchConfigVRF declares one non-default VRF.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  | MaxLength: 15 <br />Pattern: `^Vrf[A-Za-z0-9_-]\{1,12\}$` <br /> |


#### SwitchConfigVXLAN



SwitchConfigVXLAN configures the local VTEP.



_Appears in:_
- [SwitchConfigSpec](#switchconfigspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `tunnelName` _[RedundancyName](#redundancyname)_ |  |  | MaxLength: 32 <br />MinLength: 1 <br />Pattern: `^[A-Za-z][A-Za-z0-9_-]*$` <br /> |
| `sourceAddress` _[RedundancyIPv4](#redundancyipv4)_ |  |  | MaxLength: 15 <br /> |
| `evpnNVO` _[RedundancyName](#redundancyname)_ |  |  | MaxLength: 32 <br />MinLength: 1 <br />Pattern: `^[A-Za-z][A-Za-z0-9_-]*$` <br /> |
| `evpnAdminState` _[AdminState](#adminstate)_ | EVPNAdminState enables EVPN advertisement of the VNIs marked advertise. |  | Enum: [Up Down] <br /> |


#### SwitchCredentials



SwitchCredentials is the Schema for the switchcredentials API





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchCredentials` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `immutable` _boolean_ | Immutable, if set to true, ensures that data stored in the Secret cannot<br />be updated (only object metadata can be modified).<br />If not set to true, the field can be modified at any time.<br />Defaulted to nil. |  |  |
| `data` _object (keys:string, values:integer array)_ | Data contains the secret data. Each key must consist of alphanumeric<br />characters, '-', '_' or '.'. The serialized form of the secret data is a<br />base64 encoded string, representing the arbitrary (possibly non-string)<br />data value here. Described in https://tools.ietf.org/html/rfc4648#section-4 |  |  |
| `stringData` _object (keys:string, values:string)_ | stringData allows specifying non-binary secret data in string form.<br />It is provided as a write-only input field for convenience.<br />All keys and values are merged into the data field on write, overwriting any existing values.<br />The stringData field is never output when reading from the API. |  |  |
| `type` _[SecretType](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#secrettype-v1-core)_ | Used to facilitate programmatic handling of secret data.<br />More info: https://kubernetes.io/docs/concepts/configuration/secret/#secret-types |  |  |


#### SwitchDHCPRelay









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchDHCPRelay` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchDHCPRelaySpec](#switchdhcprelayspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchDHCPRelaySpec







_Appears in:_
- [SwitchDHCPRelay](#switchdhcprelay)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `vlanID` _integer_ |  |  | Maximum: 4094 <br />Minimum: 1 <br /> |
| `vrf` _[NetworkVRFName](#networkvrfname)_ |  | default | MaxLength: 15 <br />Pattern: `^(default\|Vrf[A-Za-z0-9_-]\{1,12\})$` <br /> |
| `ipv4Servers` _string array_ |  |  | MaxItems: 16 <br />items:MaxLength: 15 <br /> |
| `ipv6Servers` _string array_ |  |  | MaxItems: 16 <br />items:MaxLength: 45 <br /> |


#### SwitchEVPN









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchEVPN` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchEVPNSpec](#switchevpnspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchEVPNPeer









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchEVPNPeer` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchEVPNPeerSpec](#switchevpnpeerspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchEVPNPeerSpec



SwitchEVPNPeerSpec owns the EVPN AF of an existing shared BGP neighbor.



_Appears in:_
- [SwitchEVPNPeer](#switchevpnpeer)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `role` _string_ | Role distinguishes local VTEP participation from spine transit. | Leaf | Enum: [Leaf Transit] <br /> |
| `importRouteTargets` _[RouteIdentifier](#routeidentifier) array_ | Transit peers use explicit RT sets without local mapping references. |  | MaxItems: 64 <br />MaxLength: 21 <br />Pattern: `^((0\|[1-9][0-9]\{0,9\})\|([0-9]\{1,3\}\.)\{3\}[0-9]\{1,3\}):(0\|[1-9][0-9]\{0,9\})$` <br /> |
| `exportRouteTargets` _[RouteIdentifier](#routeidentifier) array_ |  |  | MaxItems: 64 <br />MaxLength: 21 <br />Pattern: `^((0\|[1-9][0-9]\{0,9\})\|([0-9]\{1,3\}\.)\{3\}[0-9]\{1,3\}):(0\|[1-9][0-9]\{0,9\})$` <br /> |
| `vrf` _[NetworkVRFName](#networkvrfname)_ |  | default | Enum: [default] <br />MaxLength: 15 <br />Pattern: `^(default\|Vrf[A-Za-z0-9_-]\{1,12\})$` <br /> |
| `address` _[NetworkIP](#networkip)_ |  |  | MaxLength: 45 <br /> |
| `remoteASN` _integer_ |  |  | Format: int64 <br />Maximum: 4.294967295e+09 <br />Minimum: 1 <br /> |
| `localAddress` _[NetworkIP](#networkip)_ |  |  | MaxLength: 45 <br /> |
| `adminState` _[AdminState](#adminstate)_ | AdminState controls the EVPN address family, not shared neighbor fields. | Down | Enum: [Up Down] <br /> |
| `mappingRefs` _[NetworkSwitchReference](#networkswitchreference) array_ | MappingRefs selects the local VLAN/VNI policies permitted on this peer.<br />Existing Down-only peers may omit this field; activation requires it. |  | MaxItems: 64 <br /> |
| `mappingSelector` _[LabelSelector](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#labelselector-v1-meta)_ | MappingSelector additionally selects, by label, the Manage<br />SwitchVLANVNIs of this switch whose route targets are permitted on this<br />peer, for example those produced by the intent compiler<br />(sonic.k8c.io/intent: Subnet). A selected mapping that is not compiled<br />is left out without affecting the others. Only the SwitchConfig<br />compiler honours it: the per-kind write path refuses an object that<br />sets it. Leaf role only. |  |  |


#### SwitchEVPNSpec



SwitchEVPNSpec owns global L2 advertisement on one switch.



_Appears in:_
- [SwitchEVPN](#switchevpn)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `tunnel` _[RedundancyName](#redundancyname)_ |  |  | MaxLength: 32 <br />MinLength: 1 <br />Pattern: `^[A-Za-z][A-Za-z0-9_-]*$` <br /> |
| `mappingRefs` _[NetworkSwitchReference](#networkswitchreference) array_ |  |  | MaxItems: 64 <br /> |
| `mappingSelector` _[LabelSelector](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#labelselector-v1-meta)_ | MappingSelector additionally selects, by label, the Manage<br />SwitchVLANVNIs of this switch whose VNIs are advertised, for example<br />those produced by the intent compiler (sonic.k8c.io/intent: Subnet). A<br />selected mapping that is not compiled is left out without affecting the<br />others. Only the SwitchConfig compiler honours it: the per-kind write<br />path refuses an object that sets it. |  |  |
| `adminState` _[AdminState](#adminstate)_ |  | Down | Enum: [Up Down] <br /> |


#### SwitchEnrollment



SwitchEnrollment configures how a switch enrolls.



_Appears in:_
- [SwitchSpec](#switchspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `approval` _[EnrollmentApproval](#enrollmentapproval)_ | Approval selects how the switch's enrollment certificate request is<br />approved. Automatic (the default) approves only inside an open<br />provisioning window; Manual holds every request for an operator. | Automatic | Enum: [Automatic Manual] <br /> |
| `reopenWindow` _string_ | ReopenWindow reopens the provisioning window for the current<br />provisioningGeneration when it is set to a new value, for example a<br />timestamp. The switch can then re-enroll with its existing key, without<br />an ONIE reinstall, after its certificate has expired. The identity<br />stays the same; bump provisioningGeneration to replace it. |  | MaxLength: 63 <br /> |


#### SwitchEnrollmentStatus



SwitchEnrollmentStatus reports the provisioning window and the enrollment
of the switch's current provisioning generation.



_Appears in:_
- [SwitchStatus](#switchstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `provisioningGeneration` _integer_ | ProvisioningGeneration is the generation the current window was opened for. |  |  |
| `reopenWindow` _string_ | ReopenWindow is the spec.enrollment.reopenWindow value the current<br />window was opened for. |  |  |
| `windowOpenedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#time-v1-meta)_ | WindowOpenedAt is when the current provisioning window opened. |  |  |
| `windowExpiresAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#time-v1-meta)_ | WindowExpiresAt is when the current provisioning window closes. No join<br />token is issued or redeemed after it. |  |  |
| `tokenIssuedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#time-v1-meta)_ | TokenIssuedAt is when the provisioning server last issued a join token<br />in this window. |  |  |
| `redeemedAt` _[Time](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#time-v1-meta)_ | RedeemedAt is when the join token of this window was redeemed. |  |  |
| `certificateSigningRequest` _string_ | CertificateSigningRequest is the name of the CertificateSigningRequest<br />created when the join token was redeemed. |  |  |


#### SwitchFRRMigration



SwitchFRRMigration migrates empty routing between traditional bgpcfgd and unified frrcfgd.
Deletion orphans the framework after any pending journal operation is recovered.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchFRRMigration` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchFRRMigrationSpec](#switchfrrmigrationspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchFRRMigrationSpec







_Appears in:_
- [SwitchFRRMigration](#switchfrrmigration)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `mode` _string_ | Mode selects the target framework for an empty-routing switch. Change mode<br />on the same resource; each transition requires a fresh approved preflight.<br />Traditional explicitly sets false/separated metadata, rather than restoring absent fields. |  | Enum: [Traditional Unified] <br /> |
| `approvedDigest` _string_ | ApprovedDigest approves exactly the snapshot published as observed.adoptionDigest.<br />Omit it for read-only preflight. A new Ensure requires a matching digest. |  | MaxLength: 64 <br />Pattern: `^[a-f0-9]\{64\}$` <br /> |


#### SwitchInterface



SwitchInterface is the Schema for the switchinterfaces API





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchInterface` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchInterfaceSpec](#switchinterfacespec)_ | spec defines the desired state of SwitchInterface |  |  |
| `status` _[SwitchInterfaceStatus](#switchinterfacestatus)_ | status defines the observed state of SwitchInterface |  |  |


#### SwitchInterfaceSpec



SwitchInterfaceSpec defines the desired state of SwitchInterface



_Appears in:_
- [SwitchInterface](#switchinterface)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `handle` _string_ | Handle uniquely identifies this interface on the switch. |  |  |
| `nativeName` _string_ | NativeName is the native name of the interface on the switch (e.g., "Ethernet0"). |  |  |
| `switchRef` _[LocalObjectReference](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#localobjectreference-v1-core)_ | SwitchRef is a reference to the Switch this interface is connected to. |  |  |
| `adminState` _[AdminState](#adminstate)_ | AdminState represents the desired administrative state of the interface. |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ | ManagementPolicy controls only speed, MTU and FEC ownership. AdminState<br />retains its separate opt-in management annotation. | Observe | Enum: [Observe Manage] <br /> |
| `speed` _integer_ | Speed is the existing configured port speed in Mbit/s. Omission is unowned.<br />Adoption and repair are supported; changing an adopted value is not. |  | Enum: [1000 10000 25000 100000] <br /> |
| `mtu` _integer_ | MTU is the existing configured L3 MTU. Omission preserves native defaults. |  | Maximum: 9216 <br />Minimum: 1280 <br /> |
| `fec` _string_ | FEC is an existing native FEC setting. Omission does not install a default. |  | Enum: [none rs fc] <br /> |


#### SwitchInterfaceState

_Underlying type:_ _string_





_Appears in:_
- [SwitchInterfaceStatus](#switchinterfacestatus)

| Field | Description |
| --- | --- |
| `Pending` |  |
| `Initializing` |  |
| `Ready` |  |
| `Failed` |  |


#### SwitchInterfaceStatus



SwitchInterfaceStatus defines the observed state of SwitchInterface.



_Appears in:_
- [SwitchInterface](#switchinterface)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `portConfiguration` _[NetworkResourceStatus](#networkresourcestatus)_ | PortConfiguration reports speed/MTU/FEC independently of carrier and admin state. |  |  |
| `adminState` _[AdminState](#adminstate)_ | AdminState represents the desired administrative state of the interface. |  |  |
| `operationalState` _[OperationState](#operationstate)_ | OperationalState represents the actual operational state of the interface. |  |  |
| `state` _[SwitchInterfaceState](#switchinterfacestate)_ | State represents the high-level state of the SwitchInterface. |  |  |
| `adminStateManaged` _boolean_ | AdminStateManaged reports whether the explicit admin opt-in and the manager<br />write gate were enabled for this reconciliation. It does not prove success;<br />require AdminPersistenceReady=True for the current request and generation.<br />False or absent means observed/read-only, not managed ownership. |  |  |
| `adminStateRequest` _string_ | AdminStateRequest is the observed admin-state-request annotation. Use a new<br />unique token for each annotation-only adoption and wait for this exact echo<br />together with AdminPersistenceReady=True. The echo alone is not success. |  |  |
| `adminStateDigest` _string_ | AdminStateDigest is the SHA-256 fingerprint of the reconciled admin intent,<br />including CR UID, generation, target, desired state, request and write gates.<br />It is not a digest of the complete native configuration or forwarding state. |  |  |
| `neighbor` _[Neighbor](#neighbor)_ | Neighbor is a reference to the connected neighbor device, if any. |  |  |
| `macAddress` _string_ | MacAddress is the MAC address assigned to this interface. |  |  |
| `aliasName` _string_ | AliasName is the alias name of the interface. |  |  |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#condition-v1-meta) array_ | The status of each condition is one of True, False, or Unknown. |  |  |


#### SwitchL3Interface









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchL3Interface` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchL3InterfaceSpec](#switchl3interfacespec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchL3InterfaceSpec







_Appears in:_
- [SwitchL3Interface](#switchl3interface)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `name` _string_ |  |  | MaxLength: 32 <br />Pattern: `^(Ethernet(0\|[1-9][0-9]*)\|PortChannel(0\|[1-9][0-9]\{0,3\})\|Vlan[1-9][0-9]\{0,3\}\|Loopback(0\|[1-9][0-9]\{0,3\}))$` <br /> |
| `vrf` _[NetworkVRFName](#networkvrfname)_ |  | default | MaxLength: 15 <br />Pattern: `^(default\|Vrf[A-Za-z0-9_-]\{1,12\})$` <br /> |
| `addresses` _[NetworkInterfaceAddress](#networkinterfaceaddress) array_ | Addresses retain host bits; removals are not supported. |  | MaxItems: 64 <br />MaxLength: 49 <br />MinItems: 1 <br /> |


#### SwitchMLAG









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchMLAG` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchMLAGSpec](#switchmlagspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchMLAGSpec



SwitchMLAGSpec coordinates staged, reciprocal configurations on two switches.



_Appears in:_
- [SwitchMLAG](#switchmlag)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `domainID` _integer_ |  |  | Maximum: 4095 <br />Minimum: 1 <br /> |
| `peerSwitchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `localAddress` _[RedundancyIPv4](#redundancyipv4)_ |  |  | MaxLength: 15 <br /> |
| `peerAddress` _[RedundancyIPv4](#redundancyipv4)_ |  |  | MaxLength: 15 <br /> |
| `peerLink` _[MLAGPortChannel](#mlagportchannel)_ |  |  | MaxLength: 32 <br />Pattern: `^PortChannel(0\|[1-9][0-9]\{0,3\})$` <br /> |
| `members` _[MLAGPortChannel](#mlagportchannel) array_ |  |  | MaxItems: 256 <br />MaxLength: 32 <br />MinItems: 1 <br />Pattern: `^PortChannel(0\|[1-9][0-9]\{0,3\})$` <br /> |
| `keepaliveInterval` _integer_ | KeepaliveInterval is in seconds. | 1 | Maximum: 60 <br />Minimum: 1 <br /> |
| `sessionTimeout` _integer_ | SessionTimeout is in seconds. | 30 | Maximum: 3600 <br />Minimum: 2 <br /> |


#### SwitchManagement









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchManagement` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchManagementSpec](#switchmanagementspec)_ |  |  |  |
| `status` _[HostResourceStatus](#hostresourcestatus)_ |  |  |  |


#### SwitchManagementSpec







_Appears in:_
- [SwitchManagement](#switchmanagement)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `interface` _string_ |  | eth0 | Enum: [eth0] <br /> |
| `addresses` _[ManagementAddress](#managementaddress) array_ |  |  | MaxItems: 8 <br />MinItems: 1 <br /> |
| `mac` _string_ | MAC overrides only eth0; device/base/front-panel MACs are never changed.<br />Omission leaves the active and boot MAC configuration unowned. |  | Pattern: `^([0-9a-f]\{2\}:)\{5\}[0-9a-f]\{2\}$` <br /> |
| `rollbackSeconds` _integer_ |  | 120 | Maximum: 600 <br />Minimum: 30 <br /> |


#### SwitchPortBreakout



SwitchPortBreakout manages a parent port layout. Deletion leaves hardware
unchanged; this resource deliberately has no device-cleanup finalizer.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchPortBreakout` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchPortBreakoutSpec](#switchportbreakoutspec)_ |  |  |  |
| `status` _[SwitchPortBreakoutStatus](#switchportbreakoutstatus)_ |  |  |  |


#### SwitchPortBreakoutChild



SwitchPortBreakoutChild is an observed native child, independent of agent types.



_Appears in:_
- [SwitchPortBreakoutStatus](#switchportbreakoutstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  |  |
| `lanes` _string_ |  |  |  |
| `speed` _string_ |  |  |  |
| `adminState` _[AdminState](#adminstate)_ |  |  |  |
| `mtu` _string_ |  |  |  |


#### SwitchPortBreakoutReference



SwitchPortBreakoutReference identifies a cluster-scoped Switch.



_Appears in:_
- [SwitchPortBreakoutSpec](#switchportbreakoutspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  | MaxLength: 253 <br />MinLength: 1 <br /> |


#### SwitchPortBreakoutSpec



SwitchPortBreakoutSpec requests an exact platform-supported port layout.



_Appears in:_
- [SwitchPortBreakout](#switchportbreakout)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[SwitchPortBreakoutReference](#switchportbreakoutreference)_ | SwitchRef is immutable. Target UID and endpoint are bound before writes. |  |  |
| `port` _string_ | Port is the immutable canonical native parent, not an alias or handle. |  | Pattern: `^Ethernet(0\|[1-9][0-9]*)$` <br /> |
| `mode` _string_ | Mode must exactly match one of status.supportedModes. |  | MaxLength: 128 <br />MinLength: 1 <br /> |
| `managementPolicy` _[BreakoutManagementPolicy](#breakoutmanagementpolicy)_ | Manage also requires both manager and agent write gates. | Observe | Enum: [Observe Manage] <br /> |
| `childAdminState` _[AdminState](#adminstate)_ | ChildAdminState seeds only newly created device children. Existing<br />SwitchInterface desired state and unaffected device attributes are retained. | Down | Enum: [Up Down] <br /> |


#### SwitchPortBreakoutStatus



SwitchPortBreakoutStatus reports configuration, runtime and save proof, not
carrier or forwarding health. Failed mutations never authorize inventory pruning.



_Appears in:_
- [SwitchPortBreakout](#switchportbreakout)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `observedGeneration` _integer_ |  |  |  |
| `targetIdentity` _string_ | TargetIdentity mirrors the durable metadata binding; it is not authority. |  |  |
| `mode` _string_ | Mode is the latest observed CONFIG_DB mode, not necessarily the desired mode. |  |  |
| `supportedModes` _string array_ |  |  |  |
| `children` _[SwitchPortBreakoutChild](#switchportbreakoutchild) array_ |  |  |  |
| `previousChildren` _[SwitchPortBreakoutChild](#switchportbreakoutchild) array_ | PreviousChildren retains the pre-operation inventory across interrupted<br />attempts. Only a subsequent confirmed operation can authorize its cleanup. |  |  |
| `configurationVerified` _boolean_ |  |  |  |
| `runtimeVerified` _boolean_ | RuntimeVerified confirms APPL_DB and kernel layout, not cable/link health. |  |  |
| `persistenceVerified` _boolean_ |  |  |  |
| `pending` _boolean_ | Pending indicates an unresolved operation; recovery must not blindly rerun CLI. |  |  |
| `message` _string_ |  |  |  |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#condition-v1-meta) array_ | Ready, ConfigurationReady, RuntimeReady, PersistenceReady and Progressing<br />describe this generation independently. |  |  |


#### SwitchPortChannel



SwitchPortChannel leaves device configuration intact on deletion.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchPortChannel` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchPortChannelSpec](#switchportchannelspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchPortChannelSpec



SwitchPortChannelSpec requests an additive LACP port channel.



_Appears in:_
- [SwitchPortChannel](#switchportchannel)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `name` _string_ |  |  | MaxLength: 15 <br />Pattern: `^PortChannel(0\|[1-9][0-9]\{0,3\})$` <br /> |
| `members` _string array_ |  |  | MaxItems: 256 <br />MinItems: 1 <br />items:MaxLength: 32 <br />items:Pattern: ^Ethernet(0\|[1-9][0-9]*)$ <br /> |
| `minLinks` _integer_ |  | 1 | Maximum: 256 <br />Minimum: 1 <br /> |
| `lacpMode` _string_ |  | active | Enum: [active] <br /> |
| `fastRate` _boolean_ |  | false |  |
| `mtu` _integer_ |  | 9100 | Maximum: 9216 <br />Minimum: 1280 <br /> |
| `adminState` _[AdminState](#adminstate)_ |  | Up | Enum: [Up Down] <br /> |


#### SwitchQoSBinding









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchQoSBinding` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchQoSBindingSpec](#switchqosbindingspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchQoSBindingSpec



SwitchQoSBindingSpec references existing, applied maps and schedulers on one data port.



_Appears in:_
- [SwitchQoSBinding](#switchqosbinding)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `interfaceName` _string_ |  |  | MaxLength: 32 <br />Pattern: `^Ethernet(0\|[1-9][0-9]*)$` <br /> |
| `dscpToTC` _[QoSPolicyName](#qospolicyname)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `dot1pToTC` _[QoSPolicyName](#qospolicyname)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `tcToQueue` _[QoSPolicyName](#qospolicyname)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `tcToPriorityGroup` _[QoSPolicyName](#qospolicyname)_ | TCToPriorityGroup references TC_TO_PRIORITY_GROUP_MAP through PORT_QOS_MAP.tc_to_pg_map. |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `queues` _[QoSQueueBinding](#qosqueuebinding) array_ |  |  | MaxItems: 256 <br /> |


#### SwitchQoSMap









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchQoSMap` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchQoSMapSpec](#switchqosmapspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchQoSMapSpec



SwitchQoSMapSpec defines a map; actual TC and queue bounds require device capabilities.



_Appears in:_
- [SwitchQoSMap](#switchqosmap)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `name` _[QoSPolicyName](#qospolicyname)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `type` _string_ |  |  | Enum: [DSCPToTC Dot1pToTC TCToQueue TCToPriorityGroup] <br /> |
| `entries` _[QoSMapEntry](#qosmapentry) array_ |  |  | MaxItems: 256 <br />MinItems: 1 <br /> |


#### SwitchScheduler









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchScheduler` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchSchedulerSpec](#switchschedulerspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchSchedulerSpec



SwitchSchedulerSpec configures scheduling and optional shaping, not policing.
Rates are bytes/second or packets/second according to meterType; bursts use the same unit.



_Appears in:_
- [SwitchScheduler](#switchscheduler)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `name` _[QoSPolicyName](#qospolicyname)_ |  |  | MaxLength: 32 <br />Pattern: `^[A-Za-z0-9][-A-Za-z0-9_]\{0,31\}$` <br /> |
| `algorithm` _string_ |  |  | Enum: [STRICT WRR DWRR] <br /> |
| `weight` _integer_ |  |  | Maximum: 100 <br />Minimum: 1 <br /> |
| `meterType` _string_ |  | Bytes | Enum: [Bytes Packets] <br /> |
| `committedRate` _integer_ | CEL retains the exact integer bound; OpenAPI maximum is float64 and rounds it. |  | Format: int64 <br />Minimum: 1 <br /> |
| `peakRate` _integer_ |  |  | Format: int64 <br />Minimum: 1 <br /> |
| `committedBurst` _integer_ |  |  | Format: int64 <br />Minimum: 1 <br /> |
| `peakBurst` _integer_ |  |  | Format: int64 <br />Minimum: 1 <br /> |


#### SwitchSecretKey

_Underlying type:_ _string_

SwitchSecretKey names a key in the switch's own Secret: the Secret in the
SwitchConfig's namespace with the SwitchConfig's name. Secret values are
never inlined in a SwitchConfig.

_Validation:_
- MaxLength: 253
- MinLength: 1
- Pattern: `^[-._a-zA-Z0-9]+$`

_Appears in:_
- [SwitchConfigBGPPeer](#switchconfigbgppeer)
- [SwitchConfigSNMP](#switchconfigsnmp)
- [SwitchConfigSNMPUser](#switchconfigsnmpuser)



#### SwitchSpec



SwitchSpec defines the desired state of Switch



_Appears in:_
- [Switch](#switch)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `hostname` _string_ | Hostname is configured on the switch by --ztp-mode=generated. If omitted,<br />the generated script uses the Switch object name. |  | MaxLength: 253 <br />Pattern: `^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$` <br /> |
| `management` _[Management](#management)_ |  |  |  |
| `ztp` _[ZTP](#ztp)_ | ZTP identifies the switch while it requests its initial provisioning script. |  |  |
| `containers` _[Container](#container) array_ | Containers are started with host networking and Docker's unless-stopped<br />restart policy by --ztp-mode=generated. |  |  |
| `volumes` _[Volume](#volume) array_ | Volumes are named storage sources available to containers. Generated ZTP<br />currently supports hostPath volumes only. |  |  |
| `nextBootMode` _[NextBootMode](#nextbootmode)_ | NextBootMode declares the desired behavior of the next boot. The default<br />is None. It is configured by --ztp-mode=generated. |  | Enum: [None InstallOS] <br /> |
| `macAddress` _string_ | MacAddress is the MAC address assigned to this interface. |  |  |
| `serialNumber` _string_ | SerialNumber is the hardware serial number of the switch. Enrollment<br />binds the join token to it and to MacAddress, so both are required<br />once provisioningGeneration is set. |  | MaxLength: 128 <br /> |
| `provisioningGeneration` _integer_ | ProvisioningGeneration identifies the switch's current enrolled<br />identity. Setting it to a positive value, or increasing it, opens a<br />provisioning window in which the switch can redeem a single-use join<br />token for a client certificate named switch:<name>:<tag>:<generation>,<br />where tag is derived from the Switch's UID (see SwitchIdentityTag), so<br />an identity never outlives the Switch object it was issued for. Zero,<br />the default, leaves the switch out of enrollment. It must not decrease.<br />Enrollment is active only when the manager runs with --enable-enrollment. |  | Minimum: 0 <br /> |
| `enrollment` _[SwitchEnrollment](#switchenrollment)_ | Enrollment configures how the switch enrolls. |  |  |
| `configDelivery` _[ConfigDelivery](#configdelivery)_ | ConfigDelivery selects how the switch receives its configuration.<br />Push (the default) lets the manager dial the switch's agent. Switchlet<br />means the switch's agent watches its own SwitchConfig in kube-apiserver<br />with its enrolled client certificate: the manager then opens no<br />connection to the switch, neither to deliver SwitchConfig generations<br />nor for any per-kind write or observation. The manager honours<br />Switchlet only when it runs with --enable-switchlet-delivery (off by<br />default); without it the switch is delivered by push. |  | Enum: [Push Switchlet] <br /> |
| `paused` _boolean_ | Paused stops the manager from starting any new write to this switch:<br />no new SwitchConfig generation is written or sent, and no per-kind<br />write, recovery, VLAN authority change, breakout, host configuration<br />or artifact stage reaches the switch. Reads continue. A SwitchConfig<br />generation, host transaction or artifact candidate the switch already<br />applied is still confirmed, or rolled back by the switch at its<br />deadline. Deletions of the switch's objects are held: their<br />finalizers stay until the switch is resumed. The Switch reports the<br />pause in its Paused condition, and every held object in its<br />conditions with reason SwitchPaused. Set it to false to resume. |  |  |
| `pauseReason` _string_ | PauseReason is a free-text note on why the switch is paused, for<br />example a change ticket. It is shown in the Paused condition and in<br />the message of every hold. It has no effect on its own. |  | MaxLength: 256 <br /> |
| `ports` _[PortSpec](#portspec) array_ | Ports the physical ports available on the Switch. |  |  |


#### SwitchState

_Underlying type:_ _string_

SwitchState represents the high-level state of the Switch.



_Appears in:_
- [SwitchStatus](#switchstatus)

| Field | Description |
| --- | --- |
| `Pending` |  |
| `Ready` |  |
| `Failed` |  |


#### SwitchStaticRoute









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchStaticRoute` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchStaticRouteSpec](#switchstaticroutespec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchStaticRouteSpec







_Appears in:_
- [SwitchStaticRoute](#switchstaticroute)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `vrf` _[NetworkVRFName](#networkvrfname)_ |  | default | MaxLength: 15 <br />Pattern: `^(default\|Vrf[A-Za-z0-9_-]\{1,12\})$` <br /> |
| `prefix` _[NetworkPrefix](#networkprefix)_ |  |  | MaxLength: 49 <br /> |
| `nextHops` _[StaticRouteNextHop](#staticroutenexthop) array_ |  |  | MaxItems: 64 <br />MinItems: 1 <br /> |


#### SwitchStatus



SwitchStatus defines the observed state of Switch.



_Appears in:_
- [Switch](#switch)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `state` _[SwitchState](#switchstate)_ | State represents the high-level state of the Switch. |  |  |
| `ports` _[PortStatus](#portstatus) array_ | Ports represents the status of each port on the Switch. |  |  |
| `macAddress` _string_ | MACAddress is the MAC address assigned to this switch. |  |  |
| `firmwareVersion` _string_ | FirmwareVersion is the firmware version running on this switch. |  |  |
| `sku` _string_ | SKU is the stock keeping unit of this switch. |  |  |
| `switchConfigGeneration` _integer_ | SwitchConfigGeneration is the generation of the switch's SwitchConfig.<br />It is written only while SwitchConfig delivery is enabled. |  |  |
| `appliedSwitchConfigGeneration` _integer_ | AppliedSwitchConfigGeneration is the last SwitchConfig generation the<br />switch applied completely. It is written only while SwitchConfig<br />delivery is enabled. |  |  |
| `switchConfigRevision` _string_ | SwitchConfigRevision is the revision of the spec of the switch's<br />SwitchConfig: a hash the staged rollout uses to track releases. It is<br />written only while the switch belongs to a Fabric with spec.rollout and<br />the manager runs with --switchconfig-staged-rollout. |  | MaxLength: 64 <br /> |
| `switchConfigInputs` _string_ | SwitchConfigInputs is a digest of the inputs the compiler last<br />compiled for this switch (its device objects and the schema version),<br />whether it wrote the result or holds it as pendingSwitchConfig. The<br />staged rollout compares it with the digest of the current inputs to<br />tell a switch the compiler has not reached yet from one without a<br />change. It is written only while switchConfigRevision is. |  | MaxLength: 64 <br /> |
| `pendingSwitchConfig` _[PendingSwitchConfig](#pendingswitchconfig)_ | PendingSwitchConfig is set while the compiler holds back a newer<br />revision of the switch's SwitchConfig until the switch's batch of the<br />Fabric's staged rollout is released. The switch keeps its current<br />SwitchConfig meanwhile. |  |  |
| `enrollment` _[SwitchEnrollmentStatus](#switchenrollmentstatus)_ | Enrollment reports the provisioning window and enrollment of the<br />current provisioning generation. It is written only while enrollment<br />is enabled. |  |  |
| `enrolledProvisioningGeneration` _integer_ | EnrolledProvisioningGeneration is the provisioning generation whose<br />enrollment certificate request was approved, by the manager's approver<br />or by an operator. While it equals spec.provisioningGeneration, the<br />manager grants the identity switch:<name>:<generation> access to the<br />switch's own objects in sonic-switches. Bumping<br />spec.provisioningGeneration or deleting the Switch removes that access.<br />It is written only while the CSR approver is enabled. |  |  |
| `pendingEnrollmentGrant` _[PendingEnrollmentGrant](#pendingenrollmentgrant)_ | PendingEnrollmentGrant is set while enrolledProvisioningGeneration was<br />recorded for an enrollment certificate request that is not approved<br />yet: the approver records it, and writes the identity's access, just<br />before it approves the request. If the request is denied, fails or is<br />deleted before a certificate was issued for it (the approver restarted<br />in between and the request no longer passes its checks, someone else<br />denied or deleted it, or the signer failed it after its approval),<br />enrolledProvisioningGeneration is set back, so that it never names a<br />generation for which no certificate was issued. It is removed once the<br />request is approved, denied, failed or deleted; a request for which a<br />certificate was issued keeps the generation. It is written only while<br />the CSR approver is enabled. |  |  |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#condition-v1-meta) array_ | The status of each condition is one of True, False, or Unknown. |  |  |


#### SwitchSystem









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchSystem` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchSystemSpec](#switchsystemspec)_ |  |  |  |
| `status` _[HostResourceStatus](#hostresourcestatus)_ |  |  |  |


#### SwitchSystemSpec







_Appears in:_
- [SwitchSystem](#switchsystem)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `ntp` _[SystemNTP](#systemntp)_ |  |  |  |
| `snmp` _[SystemSNMP](#systemsnmp)_ |  |  |  |


#### SwitchVLAN



SwitchVLAN manages Layer-2 VLAN configuration. Additive is the safe default;
authoritative ownership requires explicit gates and a cleanup finalizer.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchVLAN` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchVLANSpec](#switchvlanspec)_ |  |  |  |
| `status` _[SwitchVLANStatus](#switchvlanstatus)_ |  |  |  |


#### SwitchVLANMember



SwitchVLANMember declares a Layer-2 membership.



_Appears in:_
- [SubnetReleasedVLAN](#subnetreleasedvlan)
- [SubnetVLANMembers](#subnetvlanmembers)
- [SwitchVLANSpec](#switchvlanspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `interfaceName` _string_ | InterfaceName is the canonical SONiC Ethernet or PortChannel name, not an alias. |  | Pattern: `^(Ethernet(0\|[1-9][0-9]*)\|PortChannel(0\|[1-9][0-9]\{0,3\}))$` <br /> |
| `taggingMode` _string_ | TaggingMode can replace an existing mode only under Authoritative policy. |  | Enum: [tagged untagged] <br /> |


#### SwitchVLANObservedMember



SwitchVLANObservedMember includes unmanaged members, which may use interface
names outside the Ethernet/PortChannel scope allowed in spec.



_Appears in:_
- [SwitchVLANStatus](#switchvlanstatus)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `interfaceName` _string_ |  |  |  |
| `taggingMode` _string_ |  |  |  |


#### SwitchVLANReference



SwitchVLANReference identifies the cluster-scoped Switch to configure.



_Appears in:_
- [SwitchVLANSpec](#switchvlanspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | Name is the name of an existing Switch. |  | MaxLength: 253 <br />MinLength: 1 <br /> |


#### SwitchVLANSpec



SwitchVLANSpec declares a VLAN and the members that must exist.



_Appears in:_
- [SwitchVLAN](#switchvlan)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[SwitchVLANReference](#switchvlanreference)_ | SwitchRef is immutable. Only one CR may claim a switch/VLAN pair. |  |  |
| `vlanID` _integer_ | VLANID is immutable and excludes reserved VLAN IDs. |  | Maximum: 4094 <br />Minimum: 1 <br /> |
| `managementPolicy` _[VLANManagementPolicy](#vlanmanagementpolicy)_ | ManagementPolicy defaults to observation. Manage also requires both the<br />controller's observe-only gate and the agent's read-only gate to be disabled. | Observe | Enum: [Observe Manage] <br /> |
| `reconcilePolicy` _[VLANReconcilePolicy](#vlanreconcilepolicy)_ | ReconcilePolicy defaults to Additive, which never removes a member.<br />Owned also removes members that the operator added itself and that are<br />no longer declared; it never removes members that were there before or<br />that others added, and needs the manager flag --deliver-switchconfig.<br />Authoritative owns the entire VLAN membership, pruning omitted members<br />and replacing tagging modes. | Additive | Enum: [Additive Owned Authoritative] <br /> |
| `deletionPolicy` _[VLANDeletionPolicy](#vlandeletionpolicy)_ | DeletionPolicy defaults to Orphan, which leaves the VLAN and its members<br />on the switch. Delete under Authoritative deletes the VLAN, and applies<br />only to agent-confirmed ownership by this CR UID, with all authoritative<br />write gates enabled. Delete under Owned removes the members and the VLAN<br />that the operator added, once the SwitchVLAN is gone, and keeps a VLAN<br />that still has other members or is still used; it needs the manager<br />flags --deliver-switchconfig and --switchconfig-ownership. Under<br />Additive it has no effect. | Orphan | Enum: [Orphan Delete] <br /> |
| `adoptionDigest` _string_ | AdoptionDigest approves the exact agent snapshot for first takeover of an<br />existing VLAN. Review status.adoptionDigest; newly created VLANs need none. |  | Pattern: `^[a-f0-9]\{64\}$` <br /> |
| `members` _[SwitchVLANMember](#switchvlanmember) array_ | Members are the members the VLAN must have; the complete set under<br />Authoritative. ReconcilePolicy says what happens to a removed one. |  |  |


#### SwitchVLANStatus



SwitchVLANStatus reports configuration, not dataplane or forwarding health.



_Appears in:_
- [SwitchVLAN](#switchvlan)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `observedGeneration` _integer_ | ObservedGeneration is the generation last attempted by the controller. |  |  |
| `adoptionDigest` _string_ | AdoptionDigest is the latest agent snapshot digest for explicit review. |  |  |
| `ownerID` _string_ | OwnerID is the last confirmed agent owner UID, never a grant of ownership. |  |  |
| `targetIdentity` _string_ | TargetIdentity binds ownership to the Switch UID and explicit endpoint. |  |  |
| `runtimeVerified` _boolean_ | RuntimeVerified confirms CONFIG_DB only, not ASIC state or forwarding. |  |  |
| `persistenceVerified` _boolean_ | PersistenceVerified confirms the agent's durable configuration save. |  |  |
| `exists` _boolean_ | Exists is unset when existence could not be determined in this attempt. |  |  |
| `members` _[SwitchVLANObservedMember](#switchvlanobservedmember) array_ | Members is the latest successful observation, including unmanaged members. |  |  |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#condition-v1-meta) array_ | Ready and Synced are true only after confirming the requested configuration. |  |  |


#### SwitchVLANVNI









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchVLANVNI` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchVLANVNISpec](#switchvlanvnispec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchVLANVNISpec



SwitchVLANVNISpec maps an existing VLAN to an L2VNI with explicit import/export policy.



_Appears in:_
- [SwitchVLANVNI](#switchvlanvni)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `tunnel` _[RedundancyName](#redundancyname)_ |  |  | MaxLength: 32 <br />MinLength: 1 <br />Pattern: `^[A-Za-z][A-Za-z0-9_-]*$` <br /> |
| `vlanID` _integer_ |  |  | Maximum: 4094 <br />Minimum: 1 <br /> |
| `vni` _integer_ |  |  | Maximum: 1.6777215e+07 <br />Minimum: 1 <br /> |
| `routeDistinguisher` _[RouteIdentifier](#routeidentifier)_ |  |  | MaxLength: 21 <br />Pattern: `^((0\|[1-9][0-9]\{0,9\})\|([0-9]\{1,3\}\.)\{3\}[0-9]\{1,3\}):(0\|[1-9][0-9]\{0,9\})$` <br /> |
| `importRouteTargets` _[RouteIdentifier](#routeidentifier) array_ |  |  | MaxItems: 64 <br />MaxLength: 21 <br />MinItems: 1 <br />Pattern: `^((0\|[1-9][0-9]\{0,9\})\|([0-9]\{1,3\}\.)\{3\}[0-9]\{1,3\}):(0\|[1-9][0-9]\{0,9\})$` <br /> |
| `exportRouteTargets` _[RouteIdentifier](#routeidentifier) array_ |  |  | MaxItems: 64 <br />MaxLength: 21 <br />MinItems: 1 <br />Pattern: `^((0\|[1-9][0-9]\{0,9\})\|([0-9]\{1,3\}\.)\{3\}[0-9]\{1,3\}):(0\|[1-9][0-9]\{0,9\})$` <br /> |


#### SwitchVRF



SwitchVRF manages a non-management VRF without a VNI.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchVRF` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchVRFSpec](#switchvrfspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchVRFSpec







_Appears in:_
- [SwitchVRF](#switchvrf)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `name` _string_ |  |  | MaxLength: 15 <br />Pattern: `^Vrf[A-Za-z0-9_-]\{1,12\}$` <br /> |


#### SwitchVXLANTunnel









| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `SwitchVXLANTunnel` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[SwitchVXLANTunnelSpec](#switchvxlantunnelspec)_ |  |  |  |
| `status` _[NetworkResourceStatus](#networkresourcestatus)_ |  |  |  |


#### SwitchVXLANTunnelSpec







_Appears in:_
- [SwitchVXLANTunnel](#switchvxlantunnel)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchRef` _[NetworkSwitchReference](#networkswitchreference)_ |  |  |  |
| `managementPolicy` _[NetworkManagementPolicy](#networkmanagementpolicy)_ |  | Observe | Enum: [Observe Manage] <br /> |
| `name` _[RedundancyName](#redundancyname)_ |  |  | MaxLength: 32 <br />MinLength: 1 <br />Pattern: `^[A-Za-z][A-Za-z0-9_-]*$` <br /> |
| `sourceAddress` _[RedundancyIPv4](#redundancyipv4)_ |  |  | MaxLength: 15 <br /> |
| `evpnNVO` _[RedundancyName](#redundancyname)_ |  |  | MaxLength: 32 <br />MinLength: 1 <br />Pattern: `^[A-Za-z][A-Za-z0-9_-]*$` <br /> |


#### SystemNTP







_Appears in:_
- [SwitchConfigSystem](#switchconfigsystem)
- [SwitchSystemSpec](#switchsystemspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `adminState` _string_ |  | enabled | Enum: [enabled disabled] <br /> |
| `dhcp` _string_ |  | enabled | Enum: [enabled disabled] <br /> |
| `serverRole` _string_ |  | disabled | Enum: [enabled disabled] <br /> |
| `sourceInterface` _string_ |  | eth0 | Enum: [eth0] <br /> |
| `servers` _string array_ | Servers owns the configured NTP_SERVER membership. Empty removes all<br />configured servers; DHCP/vendor-generated sources remain separately checked. |  | MaxItems: 16 <br /> |
| `makeStep` _[NTPMakeStep](#ntpmakestep)_ | MakeStep lets chronyd step the clock instead of slewing it when the offset<br />exceeds ThresholdSeconds during its first Limit clock updates after start.<br />Use it on platforms whose RTC cannot be read at boot. Omission removes the<br />operator-owned drop-in. Supported only by the chrony backend. |  |  |


#### SystemSNMP







_Appears in:_
- [SwitchSystemSpec](#switchsystemspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `location` _string_ |  |  | MaxLength: 256 <br /> |
| `contact` _string_ | Empty Contact leaves the native contact input unowned. |  | MaxLength: 256 <br /> |
| `communitySecretRef` _[HostSecretKeyReference](#hostsecretkeyreference)_ | CommunitySecretRef supplies the sole read-only community. Omission declares<br />no communities. Plaintext is never allowed in this resource. |  |  |
| `users` _[SystemSNMPUser](#systemsnmpuser) array_ | Users owns the complete set of read-only SNMPv3 USM users. Omission or an<br />empty list declares no users. Passwords are referenced, never inlined. |  | MaxItems: 8 <br /> |


#### SystemSNMPUser



SystemSNMPUser is a read-only SNMPv3 user with authentication and, by
default, privacy.



_Appears in:_
- [SystemSNMP](#systemsnmp)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | Name is the USM user (security) name. |  | MaxLength: 32 <br />MinLength: 4 <br />Pattern: `^[A-Za-z0-9._-]+$` <br /> |
| `securityLevel` _string_ |  | authPriv | Enum: [authNoPriv authPriv] <br /> |
| `authProtocol` _string_ |  | SHA | Enum: [SHA] <br /> |
| `authPasswordSecretRef` _[HostSecretKeyReference](#hostsecretkeyreference)_ | AuthPasswordSecretRef supplies the authentication passphrase: 8 to 64<br />printable ASCII characters without whitespace, quotes, '\', '#', '@' or ':'. |  |  |
| `privProtocol` _string_ | PrivProtocol defaults to AES (AES-128-CFB) for authPriv. |  | Enum: [AES] <br /> |
| `privPasswordSecretRef` _[HostSecretKeyReference](#hostsecretkeyreference)_ | PrivPasswordSecretRef supplies the privacy passphrase for authPriv, with<br />the same character rules as the authentication passphrase. |  |  |


#### TrafficPolicyName

_Underlying type:_ _string_

TrafficPolicyName is a SONiC policy identifier, never a CONFIG_DB key.

_Validation:_
- MaxLength: 64
- Pattern: `^[A-Za-z][A-Za-z0-9_-]{0,63}$`

_Appears in:_
- [ACLRule](#aclrule)
- [SwitchACLBindingSpec](#switchaclbindingspec)
- [SwitchACLPolicySpec](#switchaclpolicyspec)
- [SwitchConfigACLTable](#switchconfigacltable)



#### VLANDeletionPolicy

_Underlying type:_ _string_

VLANDeletionPolicy selects release-only or guarded deletion for owned VLANs.

_Validation:_
- Enum: [Orphan Delete]

_Appears in:_
- [SwitchVLANSpec](#switchvlanspec)

| Field | Description |
| --- | --- |
| `Orphan` |  |
| `Delete` |  |


#### VLANManagementPolicy

_Underlying type:_ _string_

VLANManagementPolicy controls whether VLAN configuration may be changed.

_Validation:_
- Enum: [Observe Manage]

_Appears in:_
- [SwitchVLANSpec](#switchvlanspec)

| Field | Description |
| --- | --- |
| `Observe` |  |
| `Manage` |  |


#### VLANRange

_Underlying type:_ _string_

VLANRange is one VLAN ID or an inclusive ascending range such as 100-599.

_Validation:_
- MaxLength: 9
- Pattern: `^(409[0-4]|40[0-8][0-9]|[1-3][0-9]{3}|[1-9][0-9]{0,2})(-(409[0-4]|40[0-8][0-9]|[1-3][0-9]{3}|[1-9][0-9]{0,2}))?$`

_Appears in:_
- [SwitchConfigVLANMembership](#switchconfigvlanmembership)



#### VLANReconcilePolicy

_Underlying type:_ _string_

VLANReconcilePolicy selects which members the operator may remove: none
(Additive), those it added itself (Owned), or all undeclared ones
(Authoritative).

_Validation:_
- Enum: [Additive Owned Authoritative]

_Appears in:_
- [SwitchVLANSpec](#switchvlanspec)

| Field | Description |
| --- | --- |
| `Additive` |  |
| `Owned` |  |
| `Authoritative` |  |


#### VPC



VPC is a tenant network: a VRF on the selected switches. The intent
compiler (manager flag --enable-intent-compiler) produces one SwitchVRF per
selected switch, in Manage policy and owned by the VPC.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `VPC` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[VPCSpec](#vpcspec)_ |  |  |  |
| `status` _[VPCStatus](#vpcstatus)_ |  |  |  |


#### VPCPeering



VPCPeering leaks routes between two VPCs. Schema version 1 of SwitchConfig
cannot express route leaking between VRFs, so the intent compiler validates
a VPCPeering and reports Compiled=False with reason NotRepresentable; it
produces no device objects.





| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `apiVersion` _string_ | `sonic.k8c.io/v1alpha1` | | |
| `kind` _string_ | `VPCPeering` | | |
| `metadata` _[ObjectMeta](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#objectmeta-v1-meta)_ | Refer to Kubernetes API documentation for fields of `metadata`. |  |  |
| `spec` _[VPCPeeringSpec](#vpcpeeringspec)_ |  |  |  |
| `status` _[IntentStatus](#intentstatus)_ |  |  |  |


#### VPCPeeringSpec



VPCPeeringSpec connects the routing domains of two VPCs.



_Appears in:_
- [VPCPeering](#vpcpeering)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `vpcs` _string array_ | VPCs names the two peered VPCs. |  | MaxItems: 2 <br />MinItems: 2 <br />items:MaxLength: 253 <br />items:MinLength: 1 <br /> |


#### VPCSpec



VPCSpec is a tenant's routing domain: one VRF on every selected switch.



_Appears in:_
- [VPC](#vpc)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `switchSelector` _[LabelSelector](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#labelselector-v1-meta)_ | SwitchSelector selects the switches (normally leaves) the VPC is<br />deployed to. Every Subnet of the VPC is configured on every selected<br />switch. |  |  |


#### VPCStatus



VPCStatus records the VRF allocated to the VPC.



_Appears in:_
- [VPC](#vpc)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `creating` _[IntentCreation](#intentcreation) array_ | Creating lists the device objects the intent compiler started to create<br />and has not recorded in deviceObjects yet (write-ahead records, see<br />IntentCreation). |  |  |
| `observedGeneration` _integer_ | ObservedGeneration is the generation the intent compiler last processed. |  |  |
| `switches` _string array_ | Switches lists the switches the intent object is compiled for, in name<br />order. |  |  |
| `deviceObjects` _[IntentDeviceObject](#intentdeviceobject) array_ | DeviceObjects lists the device objects produced for this intent object,<br />in kind and name order, with their UIDs. It is the intent compiler's<br />only record of which device objects are its products: an object that is<br />not listed here (by UID) is never treated as one, whatever its name,<br />labels or owner references. |  |  |
| `conditions` _[Condition](https://kubernetes.io/docs/reference/generated/kubernetes-api/v1.35/#condition-v1-meta) array_ | Conditions are Compiled and Applied. Each aggregates the condition of<br />the same type of every produced device object; the message names the<br />objects that are not yet True. |  |  |
| `vrf` _string_ | VRF is the VRF name allocated to the VPC on every switch. It is<br />allocated once and kept for the life of the VPC, also across manager<br />restarts. |  | MaxLength: 15 <br /> |


#### Volume



Volume represents a named storage volume made available to Switch containers.
It follows the Kubernetes Pod volume model. Generated ZTP currently supports
hostPath volumes only.



_Appears in:_
- [SwitchSpec](#switchspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ | Name is the stable volume identity referenced by Container.VolumeMounts. |  | MaxLength: 63 <br />Pattern: `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$` <br /> |
| `hostPath` _[HostPathVolumeSource](#hostpathvolumesource)_ | HostPath represents a pre-existing file or directory on the SONiC host. |  |  |


#### VolumeMount



VolumeMount describes a volume mounted into a Switch container. It follows
the Kubernetes Pod volumeMount API.



_Appears in:_
- [Container](#container)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `name` _string_ |  |  |  |
| `mountPath` _string_ |  |  |  |
| `readOnly` _boolean_ |  |  |  |


#### ZTP



ZTP defines how a switch is identified while it is requesting its initial
ZTP script. SourceAddress is the address observed by the provisioning server,
which can differ from the management address used after provisioning.



_Appears in:_
- [SwitchSpec](#switchspec)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `sourceAddress` _string_ |  |  |  |
| `scriptRef` _[ZTPConfigMapReference](#ztpconfigmapreference)_ | ScriptRef identifies the complete script served when --ztp-mode=configmap.<br />It is not used by --ztp-mode=generated. |  |  |


#### ZTPConfigMapReference



ZTPConfigMapReference identifies the ConfigMap entry containing a switch's
complete ZTP script. The referenced ConfigMap may be in a provisioning
namespace chosen by the cluster administrator.



_Appears in:_
- [ZTP](#ztp)

| Field | Description | Default | Validation |
| --- | --- | --- | --- |
| `namespace` _string_ |  |  |  |
| `name` _string_ |  |  |  |
| `key` _string_ |  |  |  |


