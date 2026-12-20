# Spike: Kubernetes mechanics the switchlet relies on

Issue: #52. Design under test: [target-architecture-revised.md](../target-architecture-revised.md), sections "The switchlet", "Config delivery" and "Enrollment and switch identity".

Every answer below comes from an experiment on a local kind cluster. The scripts are in `hack/spikes/k8s-mechanics/` and can be rerun with `hack/spikes/k8s-mechanics/run-all.sh`. Output below is trimmed; `…` marks cuts.

**Test environment:** kind v0.30.0, single control-plane node, Kubernetes v1.34.0 (kubeadm defaults), kubectl v1.34.10, curl 8.18 (HTTP/2). Switch identities are client certificates with subject `CN=switch:<name>:1, O=sonic-operator:switches`, issued through the real `kubernetes.io/kube-apiserver-client` signer. The per-switch Role is the one from the design's RBAC table, plus `list`/`watch` on the Lease so that question could be answered too.

## Summary

| # | Question | Answer | Design |
| --- | --- | --- | --- |
| 1 | `resourceNames` + `metadata.name` field selector for `list`/`watch` | Works for a CR, a Secret and a Lease. Any other selector is denied. `create` cannot be scoped by name | Confirms; one gap (who creates the objects) |
| 2 | SA-created `kube-apiserver-client` CSRs, `expirationSeconds` | Signed; 30 days honoured exactly. Capped silently at the signer's maximum (1 year by default); minimum 600 s. The approver can get any identity signed except `system:masters`, including kubelet identities | Confirms, with a stronger approver requirement |
| 3 | Renewal with the current cert; requester/subject check | Works. `spec.username`/`spec.groups` are set by the API server and cannot be forged. But the switch cannot read its CSR back with `create` alone | Confirms the check; **gap**: CSR read permission |
| 4 | Watch after RoleBinding deletion | **Not cut.** New requests fail at once; open watches keep delivering, for 30 to 60 min by default and indefinitely if the client asks for a long `timeoutSeconds` | **Contradicts** "takes effect immediately" |
| 5 | What `system:authenticated` alone can do | Discovery, OpenAPI, version and health endpoints, self-reviews. Nothing else on kind | Confirms for kind; KKP unverified |
| 6 | APF flow schema for `sonic-operator:switches` | Matches certificate groups, rejects a flooding switch with 429, other switches and other clients unaffected, revoked switches still covered, watches hold no seats | Confirms |

## Q1: `resourceNames` with `list` and `watch` via a `metadata.name` field selector

**Answer: yes, for all three kinds.** With a Role whose rules carry `resourceNames: [sw1]`, `list` and `watch` are allowed when the request has the field selector `metadata.name=sw1`, and denied otherwise. That includes no selector, a label selector, `metadata.name!=…` and `metadata.name=sw2`. A selector that adds `metadata.namespace=…` to the name is still allowed. The streaming list newer client-go informers use (`watch=1&sendInitialEvents=true`) is authorized the same way. `kubectl get <kind> sw1 --watch` and `kubectl get <kind> --field-selector metadata.name=sw1` work, so client-go issues requests of this shape.

Evidence (`01-rbac-resourcenames.sh`, identity `switch:sw1:1`; the same matrix for `switchconfigs`, `secrets` and `leases`):

```text
GET …/switchconfigs?fieldSelector=metadata.name%3Dsw1                       HTTP 200
GET …/switchconfigs?fieldSelector=metadata.name%3Dsw1&watch=1&timeoutSeconds=2   HTTP 200 {"type":"ADDED",…
GET …/switchconfigs?fieldSelector=metadata.name%3Dsw1&watch=1&sendInitialEvents=true&resourceVersionMatch=NotOlderThan…  HTTP 200
GET …/switchconfigs?fieldSelector=metadata.name%3Dsw1,metadata.namespace%3Dsonic-switches   HTTP 200
GET …/switchconfigs                                       HTTP 403 … cannot list resource "switchconfigs" …
GET …/switchconfigs?labelSelector=switch%3Dsw1            HTTP 403
GET …/switchconfigs?fieldSelector=metadata.name%21%3Dsw2  HTTP 403
GET …/switchconfigs?fieldSelector=metadata.name%3Dsw2     HTTP 403 … "sw2" is forbidden … cannot list …
GET …/switchconfigs?watch=1&timeoutSeconds=2              HTTP 403 … cannot watch …
(identical results for /api/v1/namespaces/sonic-switches/secrets and …/coordination.k8s.io/v1/…/leases)
```

Writes:

```text
$ kubectl patch switchconfig sw1 --subresource=status …        switchconfig…/sw1 patched
$ kubectl patch switchconfig sw2 --subresource=status …        Forbidden … cannot get resource "switchconfigs/status"
$ kubectl patch switchconfig sw1 --type=merge -p '{"spec":…}'  Forbidden … cannot patch resource "switchconfigs"
$ kubectl replace -f lease-sw1.json   (GET + PUT, as client-go renews)   lease…/sw1 replaced
$ kubectl patch lease sw1 …          Forbidden … cannot patch resource "leases"
```

`create` cannot be scoped by name. With a Role granting `create` on `leases` with `resourceNames: [sw1]`:

```text
$ kubectl auth can-i create leases/sw1 -n sonic-switches
yes
$ kubectl create -f lease-sw1.yaml
Error from server (Forbidden): … cannot create resource "leases" in API group "coordination.k8s.io" …
```

`auth can-i` says yes, but a real create is denied, because the name is not part of the request attributes at authorization time.

**Against the design:** confirms "every rule is restricted with `resourceNames`; the switchlet lists and watches with a `metadata.name` field selector". Two details the design should state:

- The manager must create all four per-switch objects (`SwitchConfig`, Secret, Lease, `SwitchCommand`) before it writes the RoleBinding. The switchlet can never create them. This matters for the Lease, which the table lists as `get, update` without saying who creates it.
- The Lease grant `get, update` is right for client-go's lease renewal, which uses update. `patch` is not covered.

## Q2: ServiceAccount-created `kube-apiserver-client` CSRs and `expirationSeconds`

**Answer: yes.** A CSR created by a ServiceAccount (the provisioning server's role) and approved by a second ServiceAccount (the approver's role) is signed by kube-controller-manager. A 30-day `expirationSeconds` is honoured exactly. The limits:

- The signer's `--cluster-signing-duration` caps the lifetime silently. Kubeadm and kind leave it at the 1-year default. A 2-year request got 365 days, and `spec.expirationSeconds` still shows the requested value.
- Values under 600 s are rejected at creation.
- `notBefore` is backdated by 5 minutes. For the 30-day certificate, `notAfter - notBefore` is exactly 30 days, so the certificate is valid for 30 days minus 5 minutes from issuance. For a 1-hour certificate `notAfter` was issuance + 1 h (lifetime 3900 s). The switchlet should compute its renewal point from `notBefore`/`notAfter`, not from the time it asked.

Evidence (`02-csr-signing.sh`):

```text
$ kube-controller-manager flags
--cluster-signing-cert-file=/etc/kubernetes/pki/ca.crt
--cluster-signing-key-file=/etc/kubernetes/pki/ca.key
# requested at Dec 10 22:37:45 2026 GMT
$ kubectl get csr enroll-sw1 (as provisioner)
requester=system:serviceaccount:sonic-operator-system:provisioner groups=["system:serviceaccounts",…,"system:authenticated"] expirationSeconds=2592000
$ kubectl certificate approve enroll-sw1 (as approver)       approved
subject=O=sonic-operator:switches, CN=switch:sw1:1
notBefore=Dec 10 22:32:46 2026 GMT
notAfter=Jan  9 22:32:46 2027 GMT
lifetime_seconds=2592000 (requested 2592000)
$ kubectl auth whoami (with the issued cert)
Username  switch:sw1:1
Groups    [sonic-operator:switches system:authenticated]

lifetime_seconds=31536000 (requested 63072000)
The CertificateSigningRequest "enroll-short" is invalid: spec.expirationSeconds: Invalid value: 300: may not specify a duration less than 600 seconds (10 minutes)
```

What the approver needs, and what it can do:

```text
# approver role: get/list/watch CSRs, update certificatesigningrequests/approval,
#                approve on signers, resourceNames [kubernetes.io/kube-apiserver-client]
# without the signers rule:
Error from server (Forbidden): … user not permitted to approve requests with signerName "kubernetes.io/kube-apiserver-client"

# subject O=system:masters:
Error from server (Forbidden): … use of kubernetes.io/kube-apiserver-client signer with system:masters group is not allowed

# subject CN=system:node:switchlet-spike-control-plane, O=system:nodes, created by the provisioner SA, approved by the approver SA:
subject=O=system:nodes, CN=system:node:switchlet-spike-control-plane
$ kubectl auth whoami (with that cert)
Username  system:node:switchlet-spike-control-plane
Groups    [system:nodes system:authenticated]
$ kubectl get nodes
… node 'switchlet-spike-control-plane' cannot read all nodes, only its own Node object
```

The last result means the node authorizer treats the certificate as that kubelet.

**Against the design:** confirms "the cluster must sign `kubernetes.io/kube-apiserver-client` CSRs with a configurable lifetime". "Configurable" means up to the signer's `--cluster-signing-duration`. The spike also shows that the approver plus anything that can create CSRs can mint any identity except `system:masters`, including kubelets and any user or group that has RBAC bindings in the cluster. The design must treat the approver's checks as a security boundary (see proposed changes).

## Q3: renewal with the current certificate, and the approver's check

**Answer: yes, and the check is reliable.** A switch with the design's group-wide `create` on `certificatesigningrequests` can submit a renewal CSR with its current certificate. The API server overwrites `spec.username`, `spec.groups`, `spec.uid` and `spec.extra` with the authenticated identity, whatever the client sends. `spec.extra` also carries the SHA-256 fingerprint of the certificate that made the request. The approver can therefore compare the requester with the subject of the PKCS#10 request.

Evidence (`03-csr-renewal.sh`):

```text
$ kubectl create -f renew-sw1.yaml  (as switch:sw1:1, CN=switch:sw1:1)    created
spec.username=switch:sw1:1 spec.groups=["sonic-operator:switches","system:authenticated"]
subject=CN=switch:sw1:1, O=sonic-operator:switches

# submitted with spec.username "switch:sw2:1", spec.uid "forged-uid", spec.extra {forged: [yes]} and CN=switch:sw2:1
spec.username=switch:sw1:1 spec.groups=["sonic-operator:switches","system:authenticated"]
uid= extra={"authentication.kubernetes.io/credential-id":["X509SHA256=4a791f…"]}
subject=CN=switch:sw2:1, O=sonic-operator:switches

# approver check: spec.username == CN, CN starts with switch:, O is exactly sonic-operator:switches
renew-sw1:             requester switch:sw1:1 == CN switch:sw1:1, groups [O=sonic-operator:switches] -> approve
renew-sw1-forged:      requester switch:sw1:1, CN switch:sw2:1, groups [O=sonic-operator:switches] -> deny
renew-sw1-extra-group: requester switch:sw1:1, CN switch:sw1:1, groups [O=sonic-operator:admins O=sonic-operator:switches] -> deny

$ kubectl auth whoami (renewed cert)   Username switch:sw1:1
$ kubectl get switchconfig sw1 (renewed cert)   sw1  2m43s
$ kubectl get switchconfig sw1 (old cert)       sw1  2m43s     # the old certificate keeps working until it expires
```

**Gap: the switch cannot collect its certificate.** `create` alone does not let the creator read the CSR back:

```text
$ kubectl get csr renew-sw1  (as switch:sw1:1)
Error from server (Forbidden): … cannot get resource "certificatesigningrequests" … at the cluster scope
```

With a per-switch ClusterRole granting `get, list, watch, delete` on `certificatesigningrequests` with `resourceNames: [renew-sw1]`, the switch can get and field-selector-watch its own CSR and nothing else:

```text
$ kubectl get csr renew-sw1    renew-sw1 … switch:sw1:1  30d  Pending
$ kubectl get csr enroll-sw1   Forbidden
GET /apis/certificates.k8s.io/v1/certificatesigningrequests?fieldSelector=metadata.name%3Drenew-sw1&watch=1  HTTP 200
```

Because CSRs are cluster-scoped, this is a ClusterRole and ClusterRoleBinding per switch, not part of the namespaced Role. It also needs a fixed, predictable CSR name per switch. Kubelets solve this with cluster-wide `get/list/watch` on all CSRs. Here that would show every switch every other switch's CSR. Certificates are not secret, but there is no need to expose them.

**Revoked switches can still create CSRs.** With the RoleBinding deleted, the group-wide grant remains:

```text
$ kubectl get switchconfig sw1   Forbidden
$ kubectl create -f renew-sw1-revoked.yaml   certificatesigningrequest…/renew-sw1-revoked created
```

The design's rule that "the approver approves a renewal only if … its RoleBinding still exists" is therefore required, not optional. A switch can also create a CSR under another switch's fixed renewal name to block it. The approver denies it (requester mismatch), and it should delete denied CSRs at once so the name is freed.

## Q4: how quickly is an open watch cut off after the RoleBinding is deleted?

**Answer: it is not cut off.** Authorization runs once, when the watch starts. After the RoleBinding is deleted, every new request from the switch is denied immediately. Watches that are already open keep delivering every change to the switch's objects until the watch ends for another reason. A watch ends when:

- the server's timeout expires. Without `timeoutSeconds`, kube-apiserver picks a random value between `--min-request-timeout` and twice that: 30 to 60 minutes with the default of 1800 s;
- the client's own `timeoutSeconds` expires. The server honours the value even when it is far above `--min-request-timeout`, so a compromised switch can keep a watch for as long as it likes;
- the connection breaks, or kube-apiserver restarts.

Evidence, part A, default flags (`04-watch-revocation.sh`). Watches on `switchconfigs` and `secrets` with `fieldSelector=metadata.name=sw1`; the RoleBinding is deleted at t=0, and both objects are changed after that:

```text
$ kubectl delete rolebinding switch-sw1        deleted
GET …/switchconfigs/sw1                                      HTTP 403
GET …/secrets/sw1                                            HTTP 403
GET …/secrets?fieldSelector=metadata.name%3Dsw1&watch=1…     HTTP 403
$ kubectl patch switchconfig sw1 --subresource=status …      Forbidden

t+3s:   watches open/open; SwitchConfig watch saw after-revoke-1: yes; Secret watch saw after-revoke-1: yes
t+15s:  watches open/open; … yes … yes
t+90s:  watches open/open; … yes … yes
t+214s: watches open/open; … yes … yes
t+276s: watches open/open; SwitchConfig watch saw after-revoke-7: yes; Secret watch saw after-revoke-7: yes

# delete the Secret and create it again under the same name with new content (what reprovisioning with fixed names does)
Secret watch saw generation-2-secret: yes
event types: ADDED MODIFIED ×8 DELETED ADDED
# create the new Secret under a different name (sw1-g2) instead
Secret watch saw generation-2-renamed: no
```

Part B: kube-apiserver restarted with `--min-request-timeout=60`, so the server bound can be measured. The watch is opened without `timeoutSeconds`, then the RoleBinding is deleted:

```text
watch closed by server after 106s   (curl exit: HTTP 200)
watch closed by server after 121s   (polled every 5 s)
watch closed by server after 69s
watch closed by server after 84s
reconnect: GET …?fieldSelector=metadata.name%3Dsw1&watch=1   HTTP 403
```

The same watch with a client-chosen `timeoutSeconds=86400`:

```text
after 242s the watch is open (server min-request-timeout=60); last event received: "hostname":"long-1796943774", 5 s ago
```

A second full run (`run-all.sh` on a fresh cluster) reproduced part A exactly. Part B gave 111 s, 74 s and 85 s for the server-bounded watches, and the client-bounded watch was still open and receiving events after 304 s.

Restarting kube-apiserver closes all watches. On the single-node kind control plane it also cost kube-controller-manager and kube-scheduler their leader election: both went into CrashLoopBackOff for several minutes. It is not a revocation tool.

**Against the design: contradicts.** "Deleting the switch's RoleBinding takes effect immediately" and "Credential revocation: Delete the RoleBinding: immediate" hold for writes (status, Lease, command results) and for any new connection. They do not hold for reads on watches that are already open. A revoked or compromised switch keeps receiving every change to its `SwitchConfig`, Secret and `SwitchCommand`, including a new generation written under the same names. The window is up to 60 minutes by default, and unbounded if the switch is malicious.

What we need to do (see proposed changes):

1. Do not reuse object names across provisioning generations. If the per-switch objects carry the generation in their name (for example `<switch>-g<provisioningGeneration>`), revocation deletes the old objects. The old watch then sees one `DELETED` event and never sees the next generation's content (shown above). The certificate identity already contains the generation, so the Role's `resourceNames` change with it anyway.
2. On revocation, rotate every secret value that was in the switch's Secret. It was readable until the revocation and may still be cached on the device.
3. Bound connection lifetime on the switch-facing API endpoint, independently of the client. The design already has a separate load-balancer address for the management network. Give it a maximum connection or stream age (for example 10 to 15 minutes, well above the switchlet's normal re-watch interval), so that even a malicious client's watch ends. This spike did not test this; it depends on the load balancer.
4. Do not rely on `--min-request-timeout`. It only bounds clients that do not set `timeoutSeconds`.

## Q5: what can a client in no group but `system:authenticated` do?

**Answer (kind / kubeadm v1.34 defaults):** only discovery, OpenAPI, version, health and self-reviews. The only bindings for `system:authenticated` are the three default ones:

```text
ClusterRoleBinding system:basic-user        -> ClusterRole/system:basic-user        (system:authenticated)
ClusterRoleBinding system:discovery         -> ClusterRole/system:discovery         (system:authenticated)
ClusterRoleBinding system:public-info-viewer -> ClusterRole/system:public-info-viewer (system:authenticated, system:unauthenticated)
RoleBinding kube-public/kubeadm:bootstrap-signer-clusterinfo -> Role/… (system:anonymous)

system:basic-user:   create selfsubjectaccessreviews, selfsubjectrulesreviews, selfsubjectreviews
system:discovery:    get /api /api/* /apis /apis/* /healthz /livez /openapi /openapi/* /readyz /version
```

Probes as `CN=lone-client` (no O):

```text
200: /version /healthz /livez /readyz /api /apis /openapi/v2 /openapi/v3, /apis/sonic.networking.metal.ironcore.dev/v1alpha1
403: /.well-known/openid-configuration /openid/v1/jwks /metrics /api/v1/namespaces /api/v1/nodes
     default/configmaps/kube-root-ca.crt  kube-public/configmaps/cluster-info  certificatesigningrequests  switchconfigs/sw1
/openapi/v3 lists 42 group-version paths, including the CRD schemas.
```

So an authenticated client learns the server version and every API group, CRD and schema in the cluster, and nothing about objects.

A revoked switch (still in group `sonic-operator:switches`) has the same rights plus `create` on `certificatesigningrequests`:

```text
$ kubectl auth can-i --list -n sonic-switches   (as revoked switch:sw7:1)
selfsubjectreviews…, selfsubjectaccessreviews…, selfsubjectrulesreviews…  [create]
certificatesigningrequests.certificates.k8s.io                            [create]
[/api/*] [/apis/*] [/healthz] [/livez] [/openapi/*] [/readyz] [/version]  [get]
```

**Against the design:** confirms "plus what any authenticated client may do (discovery, self-review)" for kind. It slightly understates what a revoked switch keeps: CSR creation and membership in the switch flow schema. Both are harmless if the approver checks the RoleBinding.

**What kind cannot tell us:** the answer depends on the cluster's own bindings. KKP user clusters get extra RBAC from KKP addons and from whatever operators the user installs. Some managed distributions bind `system:service-account-issuer-discovery` or other roles to `system:authenticated`. Rerun `05-authenticated-baseline.sh` against a KKP user cluster before step 3; the `authn_bindings` query in it lists every such binding.

## Q6: does an APF flow schema for `sonic-operator:switches` limit those clients?

**Answer: yes.** A FlowSchema with subject `Group sonic-operator:switches` matches the `O=` group of the client certificates. It also matches revoked switches, whose requests all end in 403: APF runs before authorization. With its own PriorityLevelConfiguration (`nominalConcurrencyShares: 2`, no lending or borrowing, `Queue` with `ByUser`), one flooding switch is cut to its share and receives 429s. Another switch and a non-switch client running at the same time see no errors. Open watches hold no seats.

Evidence (`06-apf-flowschema.sh`; sw1 sends 3000 GETs with 300 in flight over one HTTP/2 connection; sw2 and lone-client each send 200 GETs with 20 in flight at the same time):

```text
# baseline, no switch flow schema: switches fall into global-default
x-kubernetes-pf-flowschema-uid: a1490702…  (global-default)
sw1 (flooding switch):  3000 CODE 200
sw2 (other switch):      200 CODE 200
lone-client:             200 CODE 200
apiserver_flowcontrol_current_limit_seats{priority_level="global-default"} 172

# FlowSchema sonic-operator-switches, matchingPrecedence 500, ByUser; PL nominalConcurrencyShares 2, Queue 64/4/10
pf_headers sw1:      HTTP/2 200  x-kubernetes-pf-flowschema-uid: 4b3b8fb8… (sonic-operator-switches)
pf_headers revoked:  HTTP/2 403  x-kubernetes-pf-flowschema-uid: 4b3b8fb8… (sonic-operator-switches)
pf_headers lone:     HTTP/2 403  x-kubernetes-pf-flowschema-uid: a1490702… (global-default)
apiserver_flowcontrol_nominal_limit_seats{priority_level="sonic-operator-switches"} 5

sw1 (flooding switch):   817 CODE 200   2183 CODE 429
sw2 (other switch):      200 CODE 200
lone-client:             200 CODE 200
apiserver_flowcontrol_rejected_requests_total{flow_schema="sonic-operator-switches",…,reason="queue-full"} 2183

revoked:  2320 CODE 403   680 CODE 429
# a second full run gave 944/2056 for sw1 and 2366/634 for revoked; sw2 and lone-client again saw no errors

50 open watches from sw1; sw2 meanwhile: 200 CODE 200
apiserver_flowcontrol_current_executing_seats{…priority_level="sonic-operator-switches"} 0
```

Without the flow schema, a single switch can borrow up to 172 seats of `global-default` and compete with every other non-system client.

**Against the design:** confirms "an API Priority and Fairness flow schema for the switch group caps what all switches together can consume". Details the design should fix:

- Use `distinguisherMethod: ByUser` and `limitResponse: Queue`, so that one switch cannot starve the other switches inside the switch priority level. Each switch has its own user name, so shuffle-sharding works per switch.
- `matchingPrecedence` must be below `global-default` (9900) and below `service-accounts` (9000). The spike used 500.
- Set `lendablePercent: 0` and `borrowingLimitPercent: 0`, otherwise the level borrows from others under load and the cap is not a cap.
- Seats are per kube-apiserver replica and are a share of that replica's `--max-requests-inflight` + `--max-mutating-requests-inflight`. NCS 2 gave 5 seats on kind (600 total). On a KKP cluster with several replicas the absolute numbers differ. Size the level against 500 switches renewing Leases and re-listing after an outage, not against kind.

## What kind cannot tell us about KKP clusters

None of the following was tested here; each needs a run against a KKP user cluster:

- **Signer configuration.** Whether KKP's user-cluster kube-controller-manager signs `kubernetes.io/kube-apiserver-client` CSRs, and its `--cluster-signing-duration`. The design says KKP clusters do; this spike only shows kubeadm does.
- **Admission.** That `CertificateSubjectRestriction` (which blocked `system:masters`) is enabled on KKP's kube-apiserver.
- **Extra RBAC** for `system:authenticated` from KKP addons (Q5).
- **Multiple kube-apiserver replicas.** RBAC changes reach each replica through its own informer. On one replica they applied at once; on several there is a short propagation delay we did not measure. APF seats are per replica.
- **The network path.** KKP exposes the user-cluster API through its own proxy layer (for example nodeport-proxy or a tunnel). Whether that layer can enforce a maximum connection lifetime, which Q4's mitigation needs, and how it treats long watches and HTTP/2 is unverified.
- **Server concurrency.** The `--max-requests-inflight` values that set APF seat counts.

## Proposed changes to target-architecture-revised.md

These were proposals when the spike was written. They have since been applied to the design doc; its section "Changed after the spike" lists each edit.

1. **Revocation (Enrollment and switch identity → Revocation; comparison table row "Credential revocation"; Security list).** Replace "takes effect immediately" with: deleting the RoleBinding denies every new request and every write at once. Watches that are already open keep delivering changes until they end, which takes up to 2 × `--min-request-timeout` (60 min by default), or longer if the client chooses. Add the mitigations:
   - per-switch objects are named per provisioning generation and deleted on revocation;
   - secret values in a revoked switch's Secret are rotated;
   - the switch-facing API endpoint enforces a maximum connection age.
2. **Per-switch RBAC table.**
   - Add `CertificateSigningRequest` (`get, list, watch, delete`, `resourceNames: [<fixed per-switch CSR name>]`), granted through a per-switch ClusterRole and ClusterRoleBinding because CSRs are cluster-scoped.
   - State that the manager creates the `SwitchConfig`, Secret, Lease and `SwitchCommand` before writing the RoleBinding, because `create` cannot be restricted by `resourceNames`.
   - If proposal 1 is adopted, the "name = switch name" header becomes "name = switch name and provisioning generation". The fleet view `kubectl get switchconfigs` then uses a label for the switch name.
3. **Approver rules (Lifetime and renewal).** Spell out the checks, because the approver can get any identity except `system:masters` signed, including kubelet identities:
   - The CN is `switch:<name>:<generation>` for an existing `Switch` at that generation, and the O set is exactly `{sonic-operator:switches}`. (Adopted as `switch:<name>:<tag>:<generation>`, where `<tag>` comes from the `Switch` UID, so that an identity of a deleted `Switch` never matches a re-created one; see the target architecture.)
   - Usages are exactly `client auth` (and `digital signature`), and `expirationSeconds` stays within policy.
   - For enrollment, `spec.username` is the provisioning server's ServiceAccount and the request matches a redeemed join token.
   - For renewal, `spec.username` equals the CN and the RoleBinding exists. The `credential-id` in `spec.extra` can optionally be recorded or checked.
   - Denied CSRs are deleted at once.
   - The approver's `approve` permission on the signer, and the provisioning server's `create` on CSRs, are cluster-admin-adjacent and should be called out under Security.
4. **"the certificate then authenticates but can do nothing beyond what every authenticated client can".** Add: plus `create` on CSRs through the group grant, and it stays subject to the switch flow schema.
5. **Cluster requirements.** "Configurable lifetime" means `expirationSeconds` is honoured up to the signer's `--cluster-signing-duration` (1 year by default; shorter values are silently capped) and is at least 600 s. `notBefore` is backdated 5 minutes. List the KKP items above as open until verified.
6. **Scale / Security (flow schema).** Record the flow schema shape: group subject, `ByUser`, `Queue`, precedence below 9000, no lending or borrowing. Note that seats are per kube-apiserver replica.
