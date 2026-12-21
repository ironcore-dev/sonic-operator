// SPDX-License-Identifier: Apache-2.0
package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	agentclient "github.com/kubermatic-labs/sonic-operator/internal/agent/agent_client/client"
	"github.com/kubermatic-labs/sonic-operator/internal/artifact"
	switchutil "github.com/kubermatic-labs/sonic-operator/internal/switch_util"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
)

type artifactRPC interface {
	Artifact(context.Context, artifact.Request) (*artifact.Result, error)
}
type ArtifactReconciler struct {
	client.Client
	APIReader      client.Reader
	ObserveOnly    bool
	AllowArtifacts bool
	NewClient      func(context.Context, client.Reader, *api.Switch) (artifactRPC, io.Closer, error)
	// MaxConcurrentReconciles bounds parallel switches. A single worker serializes
	// every switch, so with several switches staging at once a confirmation can
	// miss the switch-local five-minute deadline. controller-runtime never
	// reconciles the same object concurrently.
	MaxConcurrentReconciles int
}

// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchartifacts,verbs=get;list;watch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switchartifacts/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=configmaps;secrets,verbs=get
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches;switchmlags;switchartifactrollouts,verbs=get;list;watch

// artifactReasonWaitingForGroup is the reason of the conditions of a
// SwitchArtifact whose staging waits for another member of its spine or MLAG
// group. It also tells the gate of the other members that this one is not
// changing its switch (see artifactGroupWait).
const artifactReasonWaitingForGroup = "WaitingForGroup"

// artifactReasonTLSSecretShared is the reason of the Ready condition of a
// SwitchArtifact that is not staged because a SwitchArtifact of another
// switch declares the same agent TLS Secret (see artifactTLSShared).
const artifactReasonTLSSecretShared = "TLSSecretShared"

// artifactTLSSharedRetry is how often a SwitchArtifact refused for a shared
// agent TLS Secret is checked again. An edit of the SwitchArtifact itself is
// seen at once; the other declaration changing or going away is not watched.
const artifactTLSSharedRetry = time.Minute

// artifactStagingGate serializes the gate checks of the workers of this
// manager, and guards artifactMarked.
var artifactStagingGate sync.Mutex

// artifactMarked holds the SwitchArtifacts, by UID, whose WaitingForGroup
// marker this process wrote, and that have not passed the gate since. The
// tie-break yields only to these: a stored marker this process did not
// write may be stale (another worker, or a process that stopped between a
// stage call and its status write, may have staged since), so it counts as
// changing. After a restart nothing is yielded to until markers are written
// again; by then a SwitchArtifact whose candidate is in flight observed it
// and wrote a status that is not waiting. Two that wait for each other both
// write markers, and the one first in namespace/name order goes first.
var artifactMarked = map[types.UID]bool{}

// artifactGroupWait is the error of a SwitchArtifact whose staging waits for
// another member of its group.
type artifactGroupWait struct{ why string }

func (e *artifactGroupWait) Error() string { return e.why }

// artifactTLSShared is the refusal of a SwitchArtifact whose agent TLS Secret
// a SwitchArtifact of another switch also declares. It needs a change of
// either declaration, so it is reported in the status and retried slowly,
// not returned as a reconcile error.
type artifactTLSShared struct{ why string }

func (e *artifactTLSShared) Error() string { return e.why }

func (r *ArtifactReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).For(&api.SwitchArtifact{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: max(r.MaxConcurrentReconciles, 1)}).
		Complete(r)
}

//nolint:gocyclo // Existing safety-check sequence; split only with dedicated tests.
func (r *ArtifactReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, retErr error) {
	if r.APIReader == nil {
		return result, fmt.Errorf("artifacts require uncached API reader")
	}
	obj := &api.SwitchArtifact{}
	if err := r.APIReader.Get(ctx, req.NamespacedName, obj); err != nil {
		return result, client.IgnoreNotFound(err)
	}
	// Orphan deletion: an unconfirmed update is still reverted by the supervisor;
	// confirmed files and durable owner binding remain after resource deletion.
	if !obj.DeletionTimestamp.IsZero() {
		return result, nil
	}
	original := obj.DeepCopy()
	obj.Status.ObservedGeneration = obj.Generation
	obj.Status.ConfigurationVerified = false
	obj.Status.RuntimeVerified = false
	obj.Status.PersistenceVerified = false
	obj.Status.RecoveryPhase = "Unknown"
	obj.Status.RecoveryReason = ""
	result.RequeueAfter = 15 * time.Second
	defer func() {
		refused, isRefusal := switchletRefused(obj.Spec.SwitchName, retErr)
		if isRefusal {
			// A definite refusal, not an error: retried slowly.
			retErr, result = nil, ctrl.Result{RequeueAfter: switchletRefusalRetry}
		}
		var wait *artifactGroupWait
		waiting := errors.As(retErr, &wait)
		if waiting {
			// Not an error: retried at the poll interval. The switch is
			// not changing for this SwitchArtifact, and it must not look
			// confirmed to the gates of the others either.
			retErr, result = nil, ctrl.Result{RequeueAfter: 15 * time.Second}
			obj.Status.RecoveryPhase = "Unknown"
			obj.Status.ConfigurationVerified, obj.Status.RuntimeVerified, obj.Status.PersistenceVerified = false, false, false
		}
		held, paused := switchPaused(retErr)
		if paused {
			// Held by the switch's pause: nothing was staged.
			retErr, result = nil, ctrl.Result{RequeueAfter: switchPausedRetry}
		}
		var shared *artifactTLSShared
		tlsShared := errors.As(retErr, &shared)
		if tlsShared {
			// A refusal until either declaration changes: reported on
			// Ready, and checked again slowly, without error backoff.
			retErr, result = nil, ctrl.Result{RequeueAfter: artifactTLSSharedRetry}
		}
		ready := !isRefusal && !tlsShared && retErr == nil && obj.Spec.ManagementPolicy == "Manage" && obj.Status.ConfigurationVerified && obj.Status.RuntimeVerified && obj.Status.PersistenceVerified && obj.Status.RecoveryPhase == "Confirmed"
		for _, c := range []struct {
			name string
			ok   bool
		}{{"Ready", ready}, {"ConfigurationReady", obj.Status.ConfigurationVerified}, {"RuntimeReady", obj.Status.RuntimeVerified}, {"PersistenceReady", obj.Status.PersistenceVerified}, {"RecoveryReady", obj.Status.RecoveryPhase == "Confirmed"}} {
			state := metav1.ConditionFalse
			if c.ok {
				state = metav1.ConditionTrue
			}
			reason, message := "Reconciling", "Declared artifact lifecycle verification"
			if isRefusal {
				reason, message = networkReasonSwitchletRefusesPush, truncateMessage(refused)
			} else if paused && !c.ok {
				reason, message = reasonSwitchPaused, held
			} else if waiting {
				reason, message = artifactReasonWaitingForGroup, truncateMessage(wait.why)
			} else if tlsShared && !c.ok {
				reason, message = artifactReasonTLSSecretShared, truncateMessage(shared.why)
			} else if retErr != nil {
				reason, message = "Blocked", artifactBlockedMessage(retErr)
			} else if c.ok {
				reason = "Verified"
			}
			meta.SetStatusCondition(&obj.Status.Conditions, metav1.Condition{Type: c.name, Status: state, Reason: reason, Message: message, ObservedGeneration: obj.Generation})
		}
		patchErr := r.Status().Patch(ctx, obj, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
		if patchErr == nil {
			// The stored status is this pass's: a marker this process
			// wrote, or none.
			artifactStagingGate.Lock()
			if waiting {
				artifactMarked[obj.UID] = true
			} else {
				delete(artifactMarked, obj.UID)
			}
			artifactStagingGate.Unlock()
		}
		retErr = errors.Join(retErr, patchErr)
	}()
	sw := &api.Switch{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: obj.Spec.SwitchName}, sw); err != nil {
		return result, fmt.Errorf("artifact Switch unavailable")
	}
	port, err := strconv.Atoi(sw.Spec.Management.Port)
	if err != nil || port < 1 || port > 65535 || sw.UID == "" || sw.Spec.Management.Host == "" || !sw.DeletionTimestamp.IsZero() || obj.UID == "" {
		return result, fmt.Errorf("artifact target identity and endpoint required")
	}
	targetBytes, _ := json.Marshal(struct {
		UID        string
		Management api.Management
	}{string(sw.UID), sw.Spec.Management})
	target := artifact.Digest(targetBytes)
	if obj.Status.Target != "" && obj.Status.Target != target {
		return result, fmt.Errorf("artifact target identity or endpoint changed")
	}
	if obj.Status.Target == "" {
		obj.Status.Target = target
		return result, nil
	} // durable binding precedes all agent I/O
	if obj.Spec.ManagementPolicy != "Observe" && obj.Spec.ManagementPolicy != "Manage" && obj.Spec.ManagementPolicy != "" {
		return result, fmt.Errorf("invalid artifact management policy")
	}
	if err := r.checkArtifactClaims(ctx, obj); err != nil {
		return result, err
	}
	inputs := &resolvedInputReader{Reader: r.APIReader}
	bundle, err := resolveArtifactSources(ctx, inputs, obj, target)
	if err != nil {
		return result, err
	}
	if err = validateArtifactHostDeclaration(ctx, inputs, obj, bundle, sw); err != nil {
		return result, err
	}
	obj.Status.Identity = bundle.Identity()
	factory := r.NewClient
	if factory == nil {
		factory = newArtifactClient
	}
	connection, closer, err := factory(ctx, inputs, sw)
	if err != nil {
		return result, err
	}
	if connection == nil || closer == nil {
		return result, fmt.Errorf("artifact client unavailable")
	}
	defer func() { _ = closer.Close() }()
	// Capture the original declaration and Switch; status updates and reconnects
	// must not advance the authority used by the final admission callback.
	freshInputs := func(ctx context.Context) error {
		if err := r.artifactInputsFresh(ctx, original, sw, bundle); err != nil {
			return err
		}
		return inputs.fresh(ctx)
	}
	freshConnection, supportsFresh := connection.(agentclient.FreshArtifactClient)
	if obj.Spec.ManagementPolicy == "Manage" && !supportsFresh {
		return result, fmt.Errorf("artifact dispatch freshness capability unavailable")
	}
	// A paused switch is observed, and a candidate it awaits confirmation
	// for is confirmed, but nothing is bootstrapped or staged.
	pause := pausedNow(ctx, r.APIReader, sw.Name)
	if _, paused := switchPaused(pause); pause != nil && !paused {
		return result, pause
	}
	if !r.ObserveOnly && r.AllowArtifacts && obj.Spec.ManagementPolicy == "Manage" && pause == nil {
		if bundle.Bootstrap == nil {
			return result, fmt.Errorf("immutable Kubernetes-owned bootstrap declaration required")
		}
		if err := freshInputs(ctx); err != nil {
			return result, err
		}
		bootstrap, err := freshConnection.ArtifactFresh(ctx, artifact.Request{Operation: "bootstrap", Bundle: bundle}, freshInputs)
		if err != nil && obj.Spec.BootstrapMigrationFrom != "" && strings.Contains(err.Error(), "immutable bootstrap owner or identity conflict") {
			// The switch still records the predecessor. Retry once with the
			// approved predecessor so a capable agent replaces it in place.
			// Only on this conflict: agents without the field decode bundles
			// strictly and would reject it in every other operation.
			bootstrap, err = freshConnection.ArtifactFresh(ctx, artifact.Request{Operation: "bootstrap", Bundle: withBootstrapMigration(bundle, obj.Spec.BootstrapMigrationFrom)}, freshInputs)
		}
		if err != nil {
			return result, err
		}
		if bootstrap == nil || !bootstrap.Configuration || !bootstrap.Runtime || !bootstrap.Persistence {
			return result, fmt.Errorf("bootstrap baseline is not enforced and healthy")
		}
	}
	current, err := connection.Artifact(ctx, artifact.Request{Operation: "observe", Bundle: bundle})
	if err != nil {
		return result, err
	}
	if current == nil {
		return result, fmt.Errorf("missing artifact observation")
	}
	artifactStatus(obj, current)
	if current.Phase == "RolledBack" && current.Identity == bundle.Identity() {
		// The switch rolled back exactly this declaration (the identity binds
		// the generation). A SwitchArtifactRollout pauses on it.
		obj.Status.RolledBackGeneration = obj.Generation
	}
	if previous, ok := confirmedEarlierGeneration(obj, bundle, current); ok {
		// The switch already confirmed exactly this declaration under an earlier
		// generation (e.g. only managementPolicy changed). Staging it again would
		// restart the agent and risk a rollback for no content change.
		obj.Status.Identity = previous.Identity()
		return result, nil
	}
	if current.Phase == "Confirmed" && current.Identity == bundle.Identity() {
		obj.Status.ConfirmedGeneration = obj.Generation
	}
	if r.ObserveOnly || !r.AllowArtifacts || obj.Spec.ManagementPolicy != "Manage" {
		return result, nil
	}
	if current.Phase == "AwaitingConfirmation" && current.Identity == bundle.Identity() {
		// Discard the pre-restart transport. This handshake must validate the new
		// certificate and reach the restarted executable before confirmation.
		if err := closer.Close(); err != nil {
			return result, err
		}
		fresh, freshCloser, err := factory(ctx, inputs, sw)
		if err != nil {
			return result, err
		}
		if fresh == nil || freshCloser == nil {
			return result, fmt.Errorf("fresh artifact client unavailable")
		}
		defer func() { _ = freshCloser.Close() }()
		freshRPC, ok := fresh.(agentclient.FreshArtifactClient)
		if !ok {
			return result, fmt.Errorf("artifact dispatch freshness capability unavailable")
		}
		verified, err := fresh.Artifact(ctx, artifact.Request{Operation: "observe", Bundle: bundle})
		if err != nil {
			return result, err
		}
		if verified == nil || verified.Identity != bundle.Identity() || verified.Token != current.Token || verified.Phase != "AwaitingConfirmation" || !verified.Configuration || !verified.Runtime {
			return result, fmt.Errorf("fresh candidate health not verified")
		}
		if err := freshInputs(ctx); err != nil {
			return result, err
		}
		confirmed, err := freshRPC.ArtifactFresh(ctx, artifact.Request{Operation: "confirm", Bundle: bundle, Token: verified.Token}, freshInputs)
		if err != nil {
			return result, err
		}
		if confirmed == nil {
			return result, fmt.Errorf("missing artifact confirmation")
		}
		artifactStatus(obj, confirmed)
		if confirmed.Phase == "Confirmed" {
			obj.Status.ConfirmedGeneration = obj.Generation
		}
		return result, nil
	}
	if current.Phase == "Staged" || current.Phase == "Installing" || current.Phase == "Activating" || current.Phase == "Retiring" || current.Phase == "AwaitingConfirmation" || current.Phase == "RollingBack" || current.Phase == "RestoringAgent" || current.Phase == "WaitingForeign" || current.Phase == "RestoringBoot" || current.Phase == "ActivatingBoot" || current.Phase == "RecoveringBoot" {
		return result, nil
	}
	if current.Configuration && current.Runtime && current.Persistence && current.Phase == "Confirmed" && current.Identity == bundle.Identity() {
		return result, nil
	}
	if pause != nil {
		return result, pause
	}
	// Staging would change the switch. The agent's TLS pair must be this
	// switch's own; checked only here, so that it never blocks observing or
	// confirming a candidate already in flight.
	if err := r.checkAgentTLSUnique(ctx, obj); err != nil {
		return result, err
	}
	// The same spine and MLAG gate as a rollout's release, under one lock
	// with the markers it yields to: see artifactMarked.
	if err := r.enterStaging(ctx, obj); err != nil {
		return result, err
	}
	if err := freshInputs(ctx); err != nil {
		return result, err
	}
	// The TLS check again at the stage call's own admission, as the other
	// inputs are.
	stageFresh := func(ctx context.Context) error {
		if err := freshInputs(ctx); err != nil {
			return err
		}
		if err := pausedNow(ctx, r.APIReader, sw.Name); err != nil {
			return err
		}
		return r.checkAgentTLSUnique(ctx, original)
	}
	staged, err := freshConnection.ArtifactFresh(ctx, artifact.Request{Operation: "stage", Bundle: bundle}, stageFresh)
	if err != nil {
		return result, err
	}
	if staged == nil {
		return result, fmt.Errorf("missing artifact stage result")
	}
	artifactStatus(obj, staged)
	return result, nil
}
func (r *ArtifactReconciler) artifactInputsFresh(ctx context.Context, obj *api.SwitchArtifact, sw *api.Switch, bundle artifact.Bundle) error {
	latest := &api.SwitchArtifact{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(obj), latest); err != nil {
		return fmt.Errorf("artifact declaration unavailable before mutation")
	}
	if latest.UID != obj.UID || latest.Generation != obj.Generation || !latest.DeletionTimestamp.IsZero() || latest.Spec.ManagementPolicy != "Manage" || !reflect.DeepEqual(latest.Spec, obj.Spec) || latest.Status.Target != bundle.Target {
		return fmt.Errorf("artifact declaration changed before mutation")
	}
	latestSwitch := &api.Switch{}
	if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(sw), latestSwitch); err != nil {
		return fmt.Errorf("artifact Switch unavailable before mutation")
	}
	target, _ := json.Marshal(struct {
		UID        string
		Management api.Management
	}{string(latestSwitch.UID), latestSwitch.Spec.Management})
	if !latestSwitch.DeletionTimestamp.IsZero() || artifact.Digest(target) != bundle.Target || !sameSwitchSpecIgnoringPause(latestSwitch, sw) {
		return fmt.Errorf("artifact target changed before mutation")
	}
	fresh, err := resolveArtifactSources(ctx, r.APIReader, latest, bundle.Target)
	if err != nil {
		return err
	}
	if fresh.Identity() != bundle.Identity() {
		return fmt.Errorf("artifact source identity changed before mutation")
	}
	if err := validateArtifactHostDeclaration(ctx, r.APIReader, latest, fresh, latestSwitch); err != nil {
		return err
	}
	return r.checkArtifactClaims(ctx, obj)
}

func (r *ArtifactReconciler) checkArtifactClaims(ctx context.Context, obj *api.SwitchArtifact) error {
	claims := &api.SwitchArtifactList{}
	if err := r.APIReader.List(ctx, claims); err != nil {
		return fmt.Errorf("artifact ownership unavailable")
	}
	for _, other := range claims.Items {
		if other.UID != obj.UID && other.Spec.SwitchName == obj.Spec.SwitchName && other.Spec.ManagementPolicy == "Manage" {
			return fmt.Errorf("conflicting artifact bundle owner")
		}
	}
	return nil
}

// checkAgentTLSUnique refuses to stage a SwitchArtifact whose agent TLS pair
// is in a Secret that a SwitchArtifact of another switch also declares: both
// switches would get the same identity.
func (r *ArtifactReconciler) checkAgentTLSUnique(ctx context.Context, obj *api.SwitchArtifact) error {
	claims := &api.SwitchArtifactList{}
	if err := r.APIReader.List(ctx, claims); err != nil {
		return fmt.Errorf("artifact ownership unavailable")
	}
	if obj.Spec.ManagementPolicy == "Manage" {
		mine := agentTLSSecrets(obj)
		for i := range claims.Items {
			other := &claims.Items[i]
			if other.UID == obj.UID || other.Spec.SwitchName == obj.Spec.SwitchName {
				continue
			}
			for key, uid := range agentTLSSecrets(other) {
				if _, same := mine[key]; !same && !mapHasValue(mine, uid) {
					continue
				}
				return &artifactTLSShared{why: fmt.Sprintf("agent TLS Secret %s is also declared for switch %s by SwitchArtifact %s/%s; each switch needs its own TLS pair", key, other.Spec.SwitchName, other.Namespace, other.Name)}
			}
		}
	}
	return nil
}

// agentTLSSecrets returns the Secrets of the agent's TLS pair a SwitchArtifact
// declares: UID by "namespace/name".
func agentTLSSecrets(a *api.SwitchArtifact) map[string]string {
	out := map[string]string{}
	for _, f := range a.Spec.Files {
		if f.Slot != "AgentCertificate" && f.Slot != "AgentKey" {
			continue
		}
		for _, c := range f.Chunks {
			if c.Kind == "Secret" {
				out[a.Namespace+"/"+c.Name] = c.UID
			}
		}
	}
	return out
}

func mapHasValue(m map[string]string, v string) bool {
	if v == "" {
		return false
	}
	for _, x := range m {
		if x == v {
			return true
		}
	}
	return false
}

// checkArtifactGroup applies the spine and MLAG gate of the
// SwitchArtifactRollout to staging, for every SwitchArtifact, hand-written or
// not: the SwitchArtifact waits while a SwitchArtifact of another member of
// its groups may be changing its switch. Two that wait for each other at the
// same time go in "namespace/name" order: one that waits records it
// (artifactReasonWaitingForGroup), and a SwitchArtifact with a lower key
// does not wait for it.
func (r *ArtifactReconciler) checkArtifactGroup(ctx context.Context, obj *api.SwitchArtifact) error {
	groups, err := readArtifactGroups(ctx, r.APIReader, nil)
	if err != nil {
		return fmt.Errorf("artifact spine and MLAG groups unavailable")
	}
	key := obj.Namespace + "/" + obj.Name
	// Called with artifactStagingGate held.
	yield := func(a *api.SwitchArtifact) bool {
		return artifactWaitingForGroup(a) && key < a.Namespace+"/"+a.Name && artifactMarked[a.UID]
	}
	if why := groups.waitFor(obj.Spec.SwitchName, nil, yield); why != "" {
		return &artifactGroupWait{why: "staging " + why}
	}
	return nil
}

// enterStaging runs the gate. Whatever the outcome, no other SwitchArtifact
// yields to this one until it writes a new marker: when the gate passes it
// is about to change its switch, and when it fails its marker is written at
// the end of the pass, if the status write succeeds.
func (r *ArtifactReconciler) enterStaging(ctx context.Context, obj *api.SwitchArtifact) error {
	artifactStagingGate.Lock()
	defer artifactStagingGate.Unlock()
	delete(artifactMarked, obj.UID)
	return r.checkArtifactGroup(ctx, obj)
}

// artifactWaitingForGroup is true when the artifact controller held the
// SwitchArtifact's current generation back at the gate, which it does only
// while the switch is not changing for it.
func artifactWaitingForGroup(a *api.SwitchArtifact) bool {
	c := meta.FindStatusCondition(a.Status.Conditions, "Ready")
	return c != nil && c.Reason == artifactReasonWaitingForGroup && c.ObservedGeneration == a.Generation && a.Status.ObservedGeneration == a.Generation
}

// confirmedEarlierGeneration returns the declaration under the last confirmed
// generation when the switch reports it as confirmed and healthy and it is
// identical to the current declaration apart from the generation.
func confirmedEarlierGeneration(obj *api.SwitchArtifact, bundle artifact.Bundle, current *artifact.Result) (artifact.Bundle, bool) {
	g := obj.Status.ConfirmedGeneration
	if g <= 0 || g >= obj.Generation || current.Phase != "Confirmed" || !current.Configuration || !current.Runtime || !current.Persistence {
		return artifact.Bundle{}, false
	}
	previous := bundle
	previous.Generation = g
	return previous, current.Identity == previous.Identity()
}

// withBootstrapMigration returns a copy of bundle that approves replacing the
// bootstrap whose policy SHA-256 is from.
func withBootstrapMigration(bundle artifact.Bundle, from string) artifact.Bundle {
	if bundle.Bootstrap == nil {
		return bundle
	}
	b := *bundle.Bootstrap
	b.MigrationFrom = from
	bundle.Bootstrap = &b
	return bundle
}

func artifactStatus(obj *api.SwitchArtifact, r *artifact.Result) {
	obj.Status.RecoveryReason = r.Reason
	obj.Status.ConfigurationVerified = r.Configuration
	obj.Status.RuntimeVerified = r.Runtime
	obj.Status.PersistenceVerified = r.Persistence
	obj.Status.RecoveryPhase = r.Phase
}
func newArtifactClient(ctx context.Context, reader client.Reader, sw *api.Switch) (artifactRPC, io.Closer, error) {
	a, err := switchutil.NewAgentClientFromSwitchRef(ctx, networkBoundReader{Reader: reader, target: sw}, &corev1.LocalObjectReference{Name: sw.Name}, "")
	if err != nil {
		return nil, nil, fmt.Errorf("artifact agent connection failed")
	}
	rpc, ok := a.(agentclient.ArtifactClient)
	closer, canClose := a.(io.Closer)
	if !ok || !canClose {
		_ = closeAgentClient(a)
		return nil, nil, fmt.Errorf("artifact agent capability unavailable")
	}
	return rpc, closer, nil
}

// artifactBlockedMessage bounds the reconcile error shown in conditions. Agent
// reasons are already filtered by the client before they reach this point.
func artifactBlockedMessage(err error) string {
	const limit = 512
	message := strings.TrimSpace(err.Error())
	if len(message) > limit {
		message = message[:limit] + "..."
	}
	return message
}
