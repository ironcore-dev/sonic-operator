// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

// Reasons on CertificateSigningRequest conditions the approver writes.
const (
	csrReasonApproved = "SonicOperatorApproved"
	csrReasonDenied   = "SonicOperatorDenied"
)

var csrApproverDecisions = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "sonic_csr_approver_decisions_total",
	Help: "CertificateSigningRequests of switches the approver approved, denied or left for an operator, by kind (enrollment, renewal).",
}, []string{"kind", "decision"})

func init() {
	metrics.Registry.MustRegister(csrApproverDecisions)
}

// CSRApproverReconciler approves the client certificate requests of switches
// and denies those that fail its checks. It acts on two kinds of request for
// the kubernetes.io/kube-apiserver-client signer and leaves every other
// request alone:
//
//   - Enrollment: created by the provisioning server (EnrollmentRequester)
//     for a redeemed join token. Approved only if it is exactly the request
//     the current window's token was redeemed for, asks for the switch's
//     current identity, and was created inside the open window. With
//     spec.enrollment.approval: Manual it waits for an operator. Before it
//     approves, the approver records the enrolled generation on the Switch
//     and writes the switch's Role and RoleBinding, so the new certificate is
//     never refused for lack of access.
//   - Renewal: every request from a member of sonic-operator:switches.
//     Approved only if the requester asks for its own identity, the Switch is
//     still at that generation and enrolled, and its RoleBinding still binds
//     that identity. Otherwise it is denied and deleted at once, so a switch
//     cannot hold a request name, and a revoked switch, which keeps the
//     group-wide create on CSRs, gets nothing
//     (docs/design/spikes/k8s-mechanics.md, Q3).
//   - Any other request that asks for a switch identity (CN switch:...) or a
//     switch group (O sonic-operator:...) is denied and deleted.
type CSRApproverReconciler struct {
	client.Client
	// APIReader reads Switches, join token Secrets and RoleBindings
	// uncached: approval decisions are made on current state.
	APIReader client.Reader
	// EnrollmentRequester is the user name of the provisioning server, the
	// only creator of enrollment requests.
	EnrollmentRequester string
	// EnrollmentNamespace holds the join token Secrets. Defaults to
	// enrollment.DefaultNamespace.
	EnrollmentNamespace string
	// Access writes the per-switch RBAC. Its Namespace is where renewals
	// look for the RoleBinding.
	Access *SwitchAccessReconciler
	// Recorder emits events on Switches. Optional.
	Recorder events.EventRecorder

	// deleted holds the last state of enrollment requests seen deleted, until
	// a grant recorded for them is settled (see reconcileDeleted). Set by
	// SetupWithManager.
	deleted *deletedEnrollments
}

// finishedEnrollment is the last state of an enrollment request that was
// denied, failed or deleted; for a deleted one, as its watch delete event
// carried it.
type finishedEnrollment struct {
	uid        types.UID
	switchName string
	// issued is whether a certificate was issued for the request. A
	// finished request that was approved but has no certificate (the signer
	// failed it, or it was deleted before the signer ran) never gets one, so
	// nothing uses the access recorded for it
	// (kubermatic-labs/sonic-operator#196).
	issued bool
	// identities are the switch identities the request asked for: an
	// issued certificate uses the access of its identity.
	identities []enrollment.SwitchIdentity
}

func finishedEnrollmentOf(csr *certificatesv1.CertificateSigningRequest) finishedEnrollment {
	return finishedEnrollment{
		uid: csr.UID, switchName: csr.Annotations[enrollment.CSRAnnotationSwitch], issued: enrollment.IsIssued(csr),
		identities: enrollment.RequestedSwitchIdentities(csr.Spec.Request),
	}
}

// certificateMayBeIssued reports whether a certificate was, or may still be,
// issued for an existing request: it carries one, or it is approved and the
// signer has neither issued nor failed it yet. A request that was failed, or
// denied, never gets one (kubermatic-labs/sonic-operator#196).
func certificateMayBeIssued(csr *certificatesv1.CertificateSigningRequest) bool {
	return enrollment.IsIssued(csr) || (enrollment.IsApproved(csr) && !enrollment.IsFailed(csr) && !enrollment.IsDenied(csr))
}

// deletedEnrollmentKey identifies a deleted enrollment request. A name can
// be reused by a new request, so the UID is part of the key: a request
// created and deleted under the same name before the first deletion is
// settled does not overwrite its record.
type deletedEnrollmentKey struct {
	name string
	uid  types.UID
}

// deletedEnrollments holds the last state of deleted enrollment requests. A
// reconcile gets only the name of a deleted request; whether a grant
// recorded for it may be taken back depends on its UID and on whether it was
// approved.
type deletedEnrollments struct {
	mu      sync.Mutex
	entries map[deletedEnrollmentKey]finishedEnrollment
}

func newDeletedEnrollments() *deletedEnrollments {
	return &deletedEnrollments{entries: map[deletedEnrollmentKey]finishedEnrollment{}}
}

func (d *deletedEnrollments) record(name string, e finishedEnrollment) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.entries[deletedEnrollmentKey{name: name, uid: e.uid}] = e
}

// named returns the recorded requests deleted under name.
func (d *deletedEnrollments) named(name string) []finishedEnrollment {
	if d == nil {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []finishedEnrollment
	for k, e := range d.entries {
		if k.name == name {
			out = append(out, e)
		}
	}
	return out
}

func (d *deletedEnrollments) forget(name string, uid types.UID) {
	if d == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.entries, deletedEnrollmentKey{name: name, uid: uid})
}

// recordDeletion is a predicate that passes every event and keeps the last
// state of a deleted enrollment request for reconcileDeleted. A delete event
// whose final state is unknown (the watch missed the deletion) is not kept:
// the request may have been approved after the state the cache holds.
func (r *CSRApproverReconciler) recordDeletion() predicate.Funcs {
	return predicate.Funcs{
		DeleteFunc: func(e event.DeleteEvent) bool {
			csr, ok := e.Object.(*certificatesv1.CertificateSigningRequest)
			if !ok || e.DeleteStateUnknown || enrollment.ClassifyCSR(csr, r.EnrollmentRequester) != enrollment.CSREnrollment ||
				csr.Annotations[enrollment.CSRAnnotationSwitch] == "" {
				return true
			}
			r.deleted.record(csr.Name, finishedEnrollmentOf(csr))
			return true
		},
	}
}

// grantFailureEvents rate-limits the warning about a failing RBAC write, per
// Switch UID: the request is retried with backoff, and each retry would
// otherwise add an event. A persistent failure is reported every
// grantFailureEventInterval.
var grantFailureEvents = &eventLimiter{interval: grantFailureEventInterval, last: map[string]time.Time{}}

const grantFailureEventInterval = 5 * time.Minute

// eventLimiter lets an event through once per interval and key.
type eventLimiter struct {
	mu       sync.Mutex
	interval time.Duration
	last     map[string]time.Time
}

func (l *eventLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t, ok := l.last[key]; ok && now.Sub(t) < l.interval {
		return false
	}
	for k, t := range l.last {
		// Forget keys that would be let through anyway.
		if now.Sub(t) >= l.interval {
			delete(l.last, k)
		}
	}
	l.last[key] = now
	return true
}

// The approver's own permissions (list, watch and delete of CSRs, update of
// their approval, approve on the kube-apiserver-client signer) are in
// config/switch-access, not in the generated ClusterRole. They are bound to
// the approver's own ServiceAccount, which runs this reconciler and the
// switch access controller in a Deployment of their own (--enable-csr-approver)
// and cannot create CSRs; the manager's ServiceAccount, which runs the
// provisioning server, can create CSRs and cannot approve them
// (docs/design/spikes/k8s-mechanics.md, Q2).

func (r *CSRApproverReconciler) enrollmentNamespace() string {
	if r.EnrollmentNamespace == "" {
		return enrollment.DefaultNamespace
	}
	return r.EnrollmentNamespace
}

func (r *CSRApproverReconciler) event(sw *api.Switch, eventType, reason, note string, args ...any) {
	if r.Recorder != nil && sw != nil {
		r.Recorder.Eventf(sw, nil, eventType, reason, "ApproveCertificateSigningRequest", note, args...)
	}
}

func (r *CSRApproverReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	csr := &certificatesv1.CertificateSigningRequest{}
	if err := r.Get(ctx, req.NamespacedName, csr); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, r.reconcileDeleted(ctx, req.Name, "")
		}
		return ctrl.Result{}, err
	}
	// A failure to settle an earlier request deleted under this name does
	// not hold up the current request; it is returned afterwards, so the
	// reconcile is retried.
	settleErr := r.reconcileDeleted(ctx, req.Name, csr.UID)
	if settleErr != nil {
		logf.FromContext(ctx).Error(settleErr, "settling the grant of an earlier enrollment request deleted under this name", "csr", req.Name)
	}
	err := r.reconcileExisting(ctx, csr)
	return ctrl.Result{}, errors.Join(err, settleErr)
}

// reconcileExisting reconciles a request that exists.
func (r *CSRApproverReconciler) reconcileExisting(ctx context.Context, csr *certificatesv1.CertificateSigningRequest) error {
	kind := enrollment.ClassifyCSR(csr, r.EnrollmentRequester)
	if kind == enrollment.CSRNotOurs || !csr.DeletionTimestamp.IsZero() {
		return nil
	}
	// A finished request is left alone, except under a reserved renewal
	// name that is not the requester's own: there it still holds the name
	// another switch must renew under.
	if enrollment.IsDenied(csr) || enrollment.IsFailed(csr) {
		if kind == enrollment.CSREnrollment {
			// Denied or failed by someone else (or by this approver, which
			// took its grant back already): no certificate was issued for
			// it, so a grant recorded for it before an approval that never
			// came is taken back (kubermatic-labs/sonic-operator#182).
			if err := r.settleUnissued(ctx, csr.Name, finishedEnrollmentOf(csr)); err != nil {
				return err
			}
		}
		switch {
		case !enrollment.IsRenewalCSRName(csr.Name):
			return nil
		case kind == enrollment.CSRRenewal:
			if id, ok := enrollment.ParseSwitchUsername(csr.Spec.Username); ok && csr.Name == enrollment.RenewalCSRName(id.Name) {
				return nil
			}
			uid := csr.UID
			return client.IgnoreNotFound(r.Delete(ctx, csr, client.Preconditions{UID: &uid}))
		}
	}
	switch kind {
	case enrollment.CSRForeignSwitchIdentity:
		return r.reconcileForeign(ctx, csr)
	case enrollment.CSREnrollment:
		return r.reconcileEnrollment(ctx, csr)
	case enrollment.CSRRenewal:
		if enrollment.IsApproved(csr) {
			return nil
		}
		return r.reconcileRenewal(ctx, csr)
	}
	return nil
}

// reconcileForeign denies and deletes a request for a switch identity or a
// switch group that neither the provisioning server (enrollment) nor a
// switch (renewal) created. Only those two may ask for one; left pending,
// such a request would grant a switch's access with one mistaken manual
// approval. Deleting it also frees its name, which may be the name of a
// switch's enrollment request.
func (r *CSRApproverReconciler) reconcileForeign(ctx context.Context, csr *certificatesv1.CertificateSigningRequest) error {
	log := logf.FromContext(ctx)
	// Under a renewal name the switch whose name is held is the one
	// affected, whatever identity the request asks for.
	name, renewalName := strings.CutPrefix(csr.Name, enrollment.RenewalCSRPrefix)
	if !renewalName {
		name = enrollment.RequestedSwitchName(csr.Spec.Request)
	}
	sw, err := r.getSwitch(ctx, name)
	if err != nil {
		return err
	}
	if csr.Spec.SignerName != certificatesv1.KubeAPIServerClientSignerName || enrollment.IsDenied(csr) || enrollment.IsFailed(csr) {
		// Squats a switch's renewal name with another signer, which the
		// approver cannot deny, or holds it after someone denied it;
		// deleting frees the name.
		log.Info("Deleting a request under a switch's renewal name that is not a switch renewal", "csr", csr.Name, "requester", csr.Spec.Username, "signer", csr.Spec.SignerName)
		r.event(sw, corev1.EventTypeWarning, "ForeignSwitchIdentityDenied",
			"Deleted CertificateSigningRequest %s from %s for signer %s: renewal request names are reserved for switch renewals for %s",
			csr.Name, csr.Spec.Username, csr.Spec.SignerName, certificatesv1.KubeAPIServerClientSignerName)
		uid := csr.UID
		return client.IgnoreNotFound(r.Delete(ctx, csr, client.Preconditions{UID: &uid}))
	}
	if enrollment.IsApproved(csr) {
		// Approved by someone else; the approval cannot be undone, and the
		// identity gets no access from it unless it is enrolled anyway.
		log.Error(nil, "A request for a switch identity from neither the provisioning server nor a switch was approved by someone else",
			"csr", csr.Name, "requester", csr.Spec.Username)
		r.event(sw, corev1.EventTypeWarning, "ForeignSwitchIdentityApproved",
			"CertificateSigningRequest %s from %s asks for a switch identity and was approved by someone else", csr.Name, csr.Spec.Username)
		if !renewalName {
			return nil
		}
		// The approval cannot be undone, but the name is freed.
		uid := csr.UID
		return client.IgnoreNotFound(r.Delete(ctx, csr, client.Preconditions{UID: &uid}))
	}
	csrApproverDecisions.WithLabelValues(enrollment.CSRForeignSwitchIdentity.String(), "denied").Inc()
	r.event(sw, corev1.EventTypeWarning, "ForeignSwitchIdentityDenied",
		"Denied and deleted CertificateSigningRequest %s from %s: only the provisioning server and the switch itself may ask for a switch identity", csr.Name, csr.Spec.Username)
	log.Info("Denying and deleting a request for a switch identity from neither the provisioning server nor a switch", "csr", csr.Name, "requester", csr.Spec.Username)
	if err := r.setCondition(ctx, csr, certificatesv1.CertificateDenied,
		"Only the provisioning server (enrollment) and the switch itself (renewal) may ask for a switch identity or the switch group"); err != nil {
		return err
	}
	uid := csr.UID
	return client.IgnoreNotFound(r.Delete(ctx, csr, client.Preconditions{UID: &uid}))
}

func (r *CSRApproverReconciler) getSwitch(ctx context.Context, name string) (*api.Switch, error) {
	if name == "" {
		// An enrollment request without the switch annotation names no
		// Switch; it is denied like one for a Switch that does not exist.
		return nil, nil
	}
	sw := &api.Switch{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: name}, sw); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, err
	}
	return sw, nil
}

func (r *CSRApproverReconciler) reconcileEnrollment(ctx context.Context, csr *certificatesv1.CertificateSigningRequest) error {
	log := logf.FromContext(ctx)
	sw, err := r.getSwitch(ctx, csr.Annotations[enrollment.CSRAnnotationSwitch])
	if err != nil {
		return err
	}
	var decision enrollment.EnrollmentDecision
	checkErr := fmt.Errorf("switch %q does not exist", csr.Annotations[enrollment.CSRAnnotationSwitch])
	if sw != nil {
		secret := &corev1.Secret{}
		err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: r.enrollmentNamespace(), Name: sw.Name}, secret)
		switch {
		case apierrors.IsNotFound(err):
			secret = nil
		case err != nil:
			return err
		}
		decision, checkErr = enrollment.CheckEnrollment(csr, sw, secret)
	}

	if enrollment.IsApproved(csr) {
		// Approved by an operator (spec.enrollment.approval: Manual), or by
		// this approver before a restart. Access follows only a request that
		// passes the same checks; the approval itself cannot be undone.
		if checkErr != nil {
			// A certificate was issued for csr, so a grant recorded for it
			// before the approval stands and its marker goes: left in place,
			// a later request of the generation would take it over, and that
			// request's denial would take back the access csr's certificate
			// uses (kubermatic-labs/sonic-operator#182). The same holds for a
			// marker of another, unapproved request of csr's generation: the
			// generation was recorded for csr's identity, and its certificate
			// uses that access (kubermatic-labs/sonic-operator#191).
			if err := r.clearPendingGrantOf(ctx, sw, finishedEnrollmentOf(csr)); err != nil {
				return err
			}
			if sw != nil && sw.Status.EnrolledProvisioningGeneration != sw.Spec.ProvisioningGeneration {
				r.event(sw, corev1.EventTypeWarning, "EnrollmentNotGranted",
					"CertificateSigningRequest %s was approved, but the manager grants no API access for it: %v", csr.Name, checkErr)
			}
			log.Info("Approved enrollment request fails the approver's checks; granting no access", "csr", csr.Name, "reason", checkErr.Error())
			return nil
		}
		return r.grant(ctx, sw, csr, true)
	}

	if checkErr != nil {
		// A grant recorded for this request before a restart of the
		// approver, which never approved it, is taken back first: once the
		// request is denied it is not reconciled again.
		if err := r.withdrawGrant(ctx, sw, csr); err != nil {
			return err
		}
		// Denied enrollment requests are kept until the signer's cleanup,
		// so that the provisioning server can tell the switch it was
		// denied. Their names cannot be taken by switches: they are derived
		// from the window and the redeemed request.
		csrApproverDecisions.WithLabelValues(enrollment.CSREnrollment.String(), "denied").Inc()
		r.event(sw, corev1.EventTypeWarning, "EnrollmentDenied", "Denied CertificateSigningRequest %s: %v", csr.Name, checkErr)
		log.Info("Denying enrollment request", "csr", csr.Name, "reason", checkErr.Error())
		return r.setCondition(ctx, csr, certificatesv1.CertificateDenied, "Enrollment request denied: "+checkErr.Error())
	}
	if decision == enrollment.EnrollmentWaitForOperator {
		csrApproverDecisions.WithLabelValues(enrollment.CSREnrollment.String(), "manual").Inc()
		r.event(sw, corev1.EventTypeNormal, "EnrollmentAwaitsApproval",
			"CertificateSigningRequest %s passed the approver's checks and waits for an operator (spec.enrollment.approval: Manual)", csr.Name)
		return nil
	}

	// Access before approval: a binding for a user name with no
	// certificate grants nothing.
	if err := r.grant(ctx, sw, csr, false); err != nil {
		return err
	}
	csrApproverDecisions.WithLabelValues(enrollment.CSREnrollment.String(), "approved").Inc()
	r.event(sw, corev1.EventTypeNormal, "EnrollmentApproved", "Approved CertificateSigningRequest %s for %s",
		csr.Name, api.SwitchIdentityUsername(sw.Name, sw.UID, sw.Spec.ProvisioningGeneration))
	log.Info("Approving enrollment request", "csr", csr.Name, "switch", sw.Name, "provisioningGeneration", sw.Spec.ProvisioningGeneration)
	if err := r.setCondition(ctx, csr, certificatesv1.CertificateApproved,
		fmt.Sprintf("Enrollment of switch %s at provisioning generation %d inside its provisioning window", sw.Name, sw.Spec.ProvisioningGeneration)); err != nil {
		return err
	}
	// If this fails, the approved request is reconciled again, and its grant
	// removes the marker.
	return r.settlePendingGrant(ctx, sw, sw.Spec.ProvisioningGeneration)
}

// pendingGrantFor returns the marker that the generation was recorded for
// request csr before it was approved.
func pendingGrantFor(csr *certificatesv1.CertificateSigningRequest, gen, previous int64) *api.PendingEnrollmentGrant {
	return &api.PendingEnrollmentGrant{
		CertificateSigningRequest: csr.Name, UID: string(csr.UID),
		ProvisioningGeneration: gen, PreviousEnrolledProvisioningGeneration: previous,
	}
}

// settlePendingGrant removes status.pendingEnrollmentGrant of generation gen
// from the Switch: a request of that generation was approved, so a
// certificate was issued for it, and the recorded generation stands
// whichever request the marker names.
func (r *CSRApproverReconciler) settlePendingGrant(ctx context.Context, sw *api.Switch, gen int64) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &api.Switch{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(sw), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		p := current.Status.PendingEnrollmentGrant
		if current.UID != sw.UID || p == nil || p.ProvisioningGeneration != gen {
			return nil
		}
		original := current.DeepCopy()
		current.Status.PendingEnrollmentGrant = nil
		return r.Status().Patch(ctx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

// clearPendingGrantOf removes status.pendingEnrollmentGrant from the Switch
// for request e, for which a certificate was or may still be issued: the
// recorded generation stands, and nothing is taken back. It clears a marker
// that names e (by UID), and also one of another request of the generation
// e asked an identity of this Switch for:
// e's certificate uses the access recorded for that generation, so the
// denial or deletion of the request the marker names must not take it back
// (kubermatic-labs/sonic-operator#191). This is the match settlePendingGrant
// uses.
func (r *CSRApproverReconciler) clearPendingGrantOf(ctx context.Context, sw *api.Switch, e finishedEnrollment) error {
	if sw == nil {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &api.Switch{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(sw), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		p := current.Status.PendingEnrollmentGrant
		if current.UID != sw.UID || p == nil || (p.UID != string(e.uid) && !asksForGeneration(e.identities, current, p.ProvisioningGeneration)) {
			return nil
		}
		original := current.DeepCopy()
		current.Status.PendingEnrollmentGrant = nil
		return r.Status().Patch(ctx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
}

// asksForGeneration reports whether one of the identities is that of Switch
// sw (same name and UID tag) at generation gen.
func asksForGeneration(ids []enrollment.SwitchIdentity, sw *api.Switch, gen int64) bool {
	for _, id := range ids {
		if id.Of(sw, gen) {
			return true
		}
	}
	return false
}

// settleUnissued settles a grant recorded for enrollment request name of
// switch e.switchName once the request is finished: denied, failed or
// deleted. A request for which a certificate was issued keeps its grant and
// only clears the marker (clearPendingGrantOf). Otherwise no certificate was
// issued for it, even if it was approved (the signer failed it, or it was
// deleted before the signer ran), and withdrawGrant takes the grant back if
// the marker still names the request (kubermatic-labs/sonic-operator#196).
func (r *CSRApproverReconciler) settleUnissued(ctx context.Context, name string, e finishedEnrollment) error {
	sw, err := r.getSwitch(ctx, e.switchName)
	if err != nil || sw == nil {
		return err
	}
	if e.issued {
		return r.clearPendingGrantOf(ctx, sw, e)
	}
	return r.withdrawGrant(ctx, sw, &certificatesv1.CertificateSigningRequest{ObjectMeta: metav1.ObjectMeta{Name: name, UID: e.uid}})
}

// reconcileDeleted settles the grants of enrollment requests seen deleted
// under name, except one whose UID is current (that request still exists:
// its record is dropped). It uses each request's last state from its delete
// event (recordDeletion): a reconcile of a deleted request has only its name,
// and a grant may be taken back only for the request the marker names, and
// only if that was never approved. The records live only in memory: a
// request deleted while the approver was not running, or whose deletion was
// seen just before a restart or a leader failover, is not settled; its
// marker stays until the switch's next enrollment.
func (r *CSRApproverReconciler) reconcileDeleted(ctx context.Context, name string, current types.UID) error {
	var errs []error
	for _, e := range r.deleted.named(name) {
		if e.uid == current {
			r.deleted.forget(name, e.uid)
			continue
		}
		if err := r.settleUnissued(ctx, name, e); err != nil {
			errs = append(errs, err)
			continue
		}
		r.deleted.forget(name, e.uid)
	}
	return errors.Join(errs...)
}

// otherRequestMayBeIssued returns the name of a request other than the one
// with UID except that shows a certificate of Switch sw's identity at
// generation gen was or may still be issued, or "":
//   - an enrollment request of sw that asks for that identity and for which
//     a certificate was or may still be issued (certificateMayBeIssued);
//   - sw's renewal request (RenewalCSRName) from that identity, in any state.
//     kube-apiserver sets its spec.username from the requester's
//     credentials, so the switch holds a certificate of the identity, even
//     when the enrollment request it was issued for is gone: kube's CSR
//     cleaner removes an issued request after an hour, so after a long
//     outage of the approver only the renewal shows it
//     (kubermatic-labs/sonic-operator#208).
//
// It reads uncached: an approval, a certificate or a renewal may be newer
// than the cache.
func (r *CSRApproverReconciler) otherRequestMayBeIssued(ctx context.Context, sw *api.Switch, gen int64, except types.UID) (string, error) {
	csrs := &certificatesv1.CertificateSigningRequestList{}
	if err := r.APIReader.List(ctx, csrs, client.MatchingLabels{enrollment.CSRLabelEnrollment: "true"}); err != nil {
		return "", fmt.Errorf("listing the enrollment requests of switch %q: %w", sw.Name, err)
	}
	for i := range csrs.Items {
		c := &csrs.Items[i]
		if c.UID == except || c.Annotations[enrollment.CSRAnnotationSwitch] != sw.Name ||
			enrollment.ClassifyCSR(c, r.EnrollmentRequester) != enrollment.CSREnrollment {
			continue
		}
		if certificateMayBeIssued(c) && asksForGeneration(enrollment.RequestedSwitchIdentities(c.Spec.Request), sw, gen) {
			return c.Name, nil
		}
	}
	renewal := &certificatesv1.CertificateSigningRequest{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: enrollment.RenewalCSRName(sw.Name)}, renewal); err != nil {
		if apierrors.IsNotFound(err) {
			return "", nil
		}
		return "", fmt.Errorf("reading the renewal request of switch %q: %w", sw.Name, err)
	}
	if renewal.UID == except || enrollment.ClassifyCSR(renewal, r.EnrollmentRequester) != enrollment.CSRRenewal {
		return "", nil
	}
	if id, ok := enrollment.ParseSwitchUsername(renewal.Spec.Username); ok && id.Of(sw, gen) {
		return renewal.Name, nil
	}
	return "", nil
}

// withdrawGrant takes back the enrolled generation the approver recorded
// for enrollment request csr before it approved it, when csr is denied
// instead: the approver restarted between the grant and the approval, and
// the request no longer passes its checks (kubermatic-labs/sonic-operator#125),
// or someone else denied it, it failed, or it was deleted before it was
// approved (kubermatic-labs/sonic-operator#182).
// No certificate was issued for csr, so status.enrolledProvisioningGeneration
// goes back to the value before the grant, and the access written for it is
// removed. Nothing changes unless status.pendingEnrollmentGrant names csr
// (by UID) and the enrolled generation is still the one recorded for it: an
// approved request of the generation removes the marker (settlePendingGrant),
// and a later grant moves it to its own request (grant). Nor does it when
// another request of the switch's identity at that generation still exists
// and has, or may still get, a certificate (otherRequestMayBeIssued): then
// only the marker is removed.
//
// A request can be approved and issued between that uncached list and the
// status patch. So withdrawGrant lists again after the patch and, before it
// removes any access, restores the generation if such a request now shows
// up, or leaves it if someone recorded it again meanwhile
// (restoreWithdrawnGrant, kubermatic-labs/sonic-operator#208). The re-check
// is retried inline with a short backoff, since a retry of the reconcile
// finds no marker and would not check again; if it still fails, the
// withdrawal stands and an EnrollmentGrantRecheckFailed warning names the
// manual step. One issued
// after this second list is still granted by its own reconcile, which
// records the generation and writes the access again.
func (r *CSRApproverReconciler) withdrawGrant(ctx context.Context, sw *api.Switch, csr *certificatesv1.CertificateSigningRequest) error {
	if sw == nil {
		return nil
	}
	var withdrawn *api.PendingEnrollmentGrant
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		withdrawn = nil
		current := &api.Switch{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(sw), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		p := current.Status.PendingEnrollmentGrant
		if current.UID != sw.UID || p == nil || p.UID != string(csr.UID) {
			return nil
		}
		original := current.DeepCopy()
		current.Status.PendingEnrollmentGrant = nil
		if current.Status.EnrolledProvisioningGeneration == p.ProvisioningGeneration {
			// Another request of the generation for which a certificate was
			// or may still be issued uses the recorded generation: only the
			// marker goes (kubermatic-labs/sonic-operator#196).
			other, err := r.otherRequestMayBeIssued(ctx, current, p.ProvisioningGeneration, csr.UID)
			if err != nil {
				return err
			}
			if other == "" {
				current.Status.EnrolledProvisioningGeneration = p.PreviousEnrolledProvisioningGeneration
				withdrawn = p
			}
		}
		return r.Status().Patch(ctx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		return fmt.Errorf("taking back the enrolled generation of switch %q recorded for request %s: %w", sw.Name, csr.Name, err)
	}
	if withdrawn == nil {
		return nil
	}
	// The withdrawal is written and the marker gone: a retry of this
	// reconcile would not check again, so the re-check is retried here.
	var kept bool
	var recheckErr error
	_ = wait.ExponentialBackoffWithContext(ctx, restoreRecheckBackoff, func(ctx context.Context) (bool, error) {
		kept, recheckErr = r.restoreWithdrawnGrant(ctx, sw, csr, withdrawn)
		return recheckErr == nil, nil
	})
	if recheckErr != nil {
		logf.FromContext(ctx).Error(recheckErr, "Checking again whether a withdrawn enrolled generation is in use failed; the withdrawal stands",
			"csr", csr.Name, "switch", sw.Name, "provisioningGeneration", withdrawn.ProvisioningGeneration)
		r.event(sw, corev1.EventTypeWarning, "EnrollmentGrantRecheckFailed",
			"Provisioning generation %d, recorded for CertificateSigningRequest %s, was taken back, and the check whether another request of the generation got a certificate meanwhile failed: %v. If the switch uses a certificate of generation %d, its access is removed; reopen its enrollment window (spec.enrollment.reopenWindow) so that it enrolls again",
			withdrawn.ProvisioningGeneration, csr.Name, recheckErr, withdrawn.ProvisioningGeneration)
	}
	if kept {
		return nil
	}
	logf.FromContext(ctx).Info("Took back the enrolled generation recorded for an enrollment request that was denied, failed or deleted before a certificate was issued for it",
		"csr", csr.Name, "switch", sw.Name, "provisioningGeneration", withdrawn.ProvisioningGeneration, "enrolledProvisioningGeneration", withdrawn.PreviousEnrolledProvisioningGeneration)
	r.event(sw, corev1.EventTypeWarning, "EnrollmentGrantWithdrawn",
		"CertificateSigningRequest %s was denied, failed or deleted before a certificate was issued for it, so none was issued for provisioning generation %d: status.enrolledProvisioningGeneration, recorded for it before the approval, is set back to %d and its access is removed",
		csr.Name, withdrawn.ProvisioningGeneration, withdrawn.PreviousEnrolledProvisioningGeneration)
	if err := r.Access.Revoke(ctx, sw.Name, string(sw.UID)); err != nil {
		return fmt.Errorf("removing the access of switch %q granted for request %s: %w", sw.Name, csr.Name, err)
	}
	return nil
}

// restoreRecheckBackoff spaces the attempts of withdrawGrant's re-check
// (restoreWithdrawnGrant): five within about three seconds.
var restoreRecheckBackoff = wait.Backoff{Duration: 200 * time.Millisecond, Factor: 2, Steps: 5}

// restoreWithdrawnGrant runs after withdrawGrant set the enrolled generation
// w.ProvisioningGeneration of Switch sw back for request csr, and before it
// removes the access. It lists again (otherRequestMayBeIssued); if another
// request now shows that a certificate of the generation was or may still be
// issued, and the Switch is still as the withdrawal left it (same object, at
// that generation, the previous generation enrolled, no marker), it records
// the generation again. kept reports that the Switch is enrolled at the
// generation again, restored here or by a grant meanwhile: its access stays.
// Otherwise the withdrawal stands.
func (r *CSRApproverReconciler) restoreWithdrawnGrant(ctx context.Context, sw *api.Switch, csr *certificatesv1.CertificateSigningRequest, w *api.PendingEnrollmentGrant) (kept bool, err error) {
	other, err := r.otherRequestMayBeIssued(ctx, sw, w.ProvisioningGeneration, csr.UID)
	if err != nil {
		return false, err
	}
	var restored bool
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		kept, restored = false, false
		current := &api.Switch{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(sw), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != sw.UID || !current.DeletionTimestamp.IsZero() || current.Spec.ProvisioningGeneration != w.ProvisioningGeneration {
			return nil
		}
		switch current.Status.EnrolledProvisioningGeneration {
		case w.ProvisioningGeneration:
			// A grant of the generation recorded it again meanwhile, and
			// wrote its access.
			kept = true
			return nil
		case w.PreviousEnrolledProvisioningGeneration:
		default:
			return nil
		}
		if other == "" || current.Status.PendingEnrollmentGrant != nil {
			return nil
		}
		original := current.DeepCopy()
		current.Status.EnrolledProvisioningGeneration = w.ProvisioningGeneration
		if err := r.Status().Patch(ctx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		kept, restored = true, true
		return nil
	})
	if err != nil {
		return false, err
	}
	if restored {
		logf.FromContext(ctx).Info("Restored the enrolled generation taken back for a request that got no certificate: another request of the generation got one meanwhile",
			"csr", csr.Name, "other", other, "switch", sw.Name, "provisioningGeneration", w.ProvisioningGeneration)
		r.event(sw, corev1.EventTypeNormal, "EnrollmentGrantRestored",
			"Provisioning generation %d was taken back for CertificateSigningRequest %s, which got no certificate, and is recorded again: %s shows that a certificate of the generation was or may still be issued. Its access stays",
			w.ProvisioningGeneration, csr.Name, other)
	}
	return kept, nil
}

// grant records the enrolled generation on the Switch and writes its RBAC.
// If writing the RBAC fails, the recorded generation is taken back, so the
// Switch never reports an enrollment whose access was not granted.
//
// For a request that is not approved yet (approved false) the generation is
// recorded together with status.pendingEnrollmentGrant, which names csr and
// the generation recorded before: if the approver restarts before it
// approves csr and csr is denied afterwards, withdrawGrant sets it back. A
// marker of an earlier request of the same generation that was never
// approved, or that was approved and failed, moves to csr; one of an
// earlier request that was approved and not failed, or that no longer
// exists, is removed (markedRequestMayBeInUse). For an approved request the
// marker of its generation is removed (settlePendingGrant).
func (r *CSRApproverReconciler) grant(ctx context.Context, sw *api.Switch, csr *certificatesv1.CertificateSigningRequest, approved bool) error {
	gen := sw.Spec.ProvisioningGeneration
	var recorded bool
	var previous int64
	// clearedGone is the marker cleared because the request it named is gone.
	var clearedGone *api.PendingEnrollmentGrant
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		recorded, clearedGone = false, nil
		current := &api.Switch{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(sw), current); err != nil {
			return err
		}
		if current.UID != sw.UID || current.Spec.ProvisioningGeneration != gen {
			return fmt.Errorf("switch %q changed while its enrollment was approved", sw.Name)
		}
		original := current.DeepCopy()
		p := current.Status.PendingEnrollmentGrant
		if current.Status.EnrolledProvisioningGeneration == gen {
			switch {
			case p == nil || p.ProvisioningGeneration != gen:
				sw = current
				return nil
			case approved:
				current.Status.PendingEnrollmentGrant = nil
			case p.UID == string(csr.UID):
				sw = current
				return nil
			default:
				// The marker names another request of the generation. If a
				// certificate was or may still be issued for that one, it
				// uses the recorded generation: the marker goes instead of
				// moving to csr, whose denial would otherwise take that
				// access back (kubermatic-labs/sonic-operator#191). So it
				// does if that request is gone: a certificate may have been
				// issued for it, and its record may be lost with a restart
				// of the approver (kubermatic-labs/sonic-operator#196).
				inUse, gone, err := r.markedRequestMayBeInUse(ctx, p)
				if err != nil {
					return err
				}
				if inUse {
					if gone {
						clearedGone = p
					}
					current.Status.PendingEnrollmentGrant = nil
				} else {
					current.Status.PendingEnrollmentGrant = pendingGrantFor(csr, gen, p.PreviousEnrolledProvisioningGeneration)
				}
			}
			if err := r.Status().Patch(ctx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
				return err
			}
			sw = current
			return nil
		}
		previous = current.Status.EnrolledProvisioningGeneration
		current.Status.EnrolledProvisioningGeneration = gen
		current.Status.PendingEnrollmentGrant = nil
		if !approved {
			current.Status.PendingEnrollmentGrant = pendingGrantFor(csr, gen, previous)
		}
		if err := r.Status().Patch(ctx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{})); err != nil {
			return err
		}
		recorded = true
		sw = current
		return nil
	})
	if err != nil {
		return err
	}
	if clearedGone != nil {
		// Nothing can take this generation back any more: report it, so
		// that an operator who knows the gone request was never issued a
		// certificate can bump the provisioning generation.
		r.event(sw, corev1.EventTypeWarning, "EnrollmentGrantMarkerCleared",
			"CertificateSigningRequest %s, for which provisioning generation %d was recorded before its approval, no longer exists; a certificate may have been issued for it, so the generation stays enrolled even if %s is denied. Bump spec.provisioningGeneration if %s never got a certificate",
			clearedGone.CertificateSigningRequest, clearedGone.ProvisioningGeneration, csr.Name, clearedGone.CertificateSigningRequest)
	}
	granted := sw
	if err := r.Access.Grant(ctx, granted); err != nil {
		// Objects that need an operator are reported on the Switch here, not
		// only by the switch access controller: after ungrant below that one
		// sees a switch that is not enrolled, and keeps the condition only
		// while an object blocks the current identity's grant
		// (revokeSwitch).
		var incomplete *RevocationIncompleteError
		if errors.As(err, &incomplete) {
			if reportErr := r.Access.reportRevocation(ctx, granted, err); reportErr != nil {
				logf.FromContext(ctx).Error(reportErr, "reporting the objects that hold up the access of a switch", "switch", granted.Name)
			}
			if incomplete.Granted {
				// The access is written; what is left cannot reach it.
				return r.confirmGrant(ctx, granted)
			}
		}
		if grantFailureEvents.allow(string(granted.UID), time.Now()) {
			r.event(granted, corev1.EventTypeWarning, "EnrollmentAccessFailed",
				"Could not write the API access (Lease, Role, RoleBinding) of %s, so its enrollment request is not approved yet and is retried: %v",
				api.SwitchIdentityUsername(granted.Name, granted.UID, granted.Spec.ProvisioningGeneration), err)
		}
		if recorded {
			return errors.Join(err, r.ungrant(ctx, granted, previous))
		}
		return err
	}
	return r.confirmGrant(ctx, granted)
}

// markedRequestMayBeInUse reports whether a certificate of the request
// marker p names may use the recorded generation, so the marker must be
// cleared rather than moved to another request: the request is gone (no
// request of that name, or one with another UID), so whether a certificate
// was issued for it can no longer be told, or a certificate was or may still
// be issued for it (certificateMayBeIssued). It is false only for a request
// that still exists and will never get a certificate. It reads uncached: the
// approval may be newer than the cache.
//
// gone reports that the request no longer exists.
func (r *CSRApproverReconciler) markedRequestMayBeInUse(ctx context.Context, p *api.PendingEnrollmentGrant) (inUse, gone bool, err error) {
	named := &certificatesv1.CertificateSigningRequest{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: p.CertificateSigningRequest}, named); err != nil {
		if apierrors.IsNotFound(err) {
			return true, true, nil
		}
		return false, false, err
	}
	if string(named.UID) != p.UID {
		return true, true, nil
	}
	return certificateMayBeIssued(named), false, nil
}

// ungrant takes back a recorded enrolled generation after writing the
// switch's RBAC failed, and removes what was written of it. The request
// stays unapproved and is checked again.
func (r *CSRApproverReconciler) ungrant(ctx context.Context, granted *api.Switch, previous int64) error {
	gen := granted.Spec.ProvisioningGeneration
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &api.Switch{}
		if err := r.APIReader.Get(ctx, client.ObjectKeyFromObject(granted), current); err != nil {
			return client.IgnoreNotFound(err)
		}
		if current.UID != granted.UID || current.Status.EnrolledProvisioningGeneration != gen {
			return nil
		}
		original := current.DeepCopy()
		current.Status.EnrolledProvisioningGeneration = previous
		if p := current.Status.PendingEnrollmentGrant; p != nil && p.ProvisioningGeneration == gen {
			current.Status.PendingEnrollmentGrant = nil
		}
		return r.Status().Patch(ctx, current, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
	})
	if err != nil {
		return fmt.Errorf("taking back the enrolled generation of switch %q after granting its access failed: %w", granted.Name, err)
	}
	if err := r.Access.Revoke(ctx, granted.Name, string(granted.UID)); err != nil {
		return fmt.Errorf("removing the partly written access of switch %q: %w", granted.Name, err)
	}
	return nil
}

// confirmGrant re-reads the Switch after its RBAC was written for granted.
// If the Switch was deleted, re-created or moved to another provisioning
// generation in the meantime, the switch access controller may already have
// revoked the old identity before the binding above was written; nothing
// would remove that binding until the Switch changes again. confirmGrant
// then writes the RBAC for the current state (revoking, or granting the
// current identity) and returns an error, so the request is not approved and
// is checked again. A change after this check reaches the switch access
// controller as an event and finds the binding already written, so it is
// revoked there.
func (r *CSRApproverReconciler) confirmGrant(ctx context.Context, granted *api.Switch) error {
	current, err := r.getSwitch(ctx, granted.Name)
	if err != nil {
		return err
	}
	if current != nil && current.UID == granted.UID && switchEnrolled(current) &&
		current.Spec.ProvisioningGeneration == granted.Spec.ProvisioningGeneration {
		return nil
	}
	switch {
	case current == nil:
		err = r.Access.Revoke(ctx, granted.Name, "")
	case switchEnrolled(current):
		err = r.Access.Grant(ctx, current)
	default:
		err = r.Access.Revoke(ctx, current.Name, string(current.UID))
	}
	if err != nil {
		return fmt.Errorf("switch %q changed while access for %s was granted, and correcting its access failed: %w",
			granted.Name, api.SwitchIdentityUsername(granted.Name, granted.UID, granted.Spec.ProvisioningGeneration), err)
	}
	return fmt.Errorf("switch %q changed while access for %s was granted; access follows the current Switch, the request is checked again",
		granted.Name, api.SwitchIdentityUsername(granted.Name, granted.UID, granted.Spec.ProvisioningGeneration))
}

func (r *CSRApproverReconciler) reconcileRenewal(ctx context.Context, csr *certificatesv1.CertificateSigningRequest) error {
	log := logf.FromContext(ctx)
	id, checkErr := enrollment.CheckRenewal(csr)
	var sw *api.Switch
	if id.Name != "" {
		var err error
		if sw, err = r.getSwitch(ctx, id.Name); err != nil {
			return err
		}
	}
	if checkErr == nil {
		reason, err := r.checkRenewalAccess(ctx, sw, id)
		if err != nil {
			return err
		}
		if reason != "" {
			checkErr = errors.New(reason)
		}
	}
	if checkErr != nil {
		csrApproverDecisions.WithLabelValues(enrollment.CSRRenewal.String(), "denied").Inc()
		r.event(sw, corev1.EventTypeWarning, "RenewalDenied", "Denied CertificateSigningRequest %s from %s: %v", csr.Name, csr.Spec.Username, checkErr)
		log.Info("Denying and deleting renewal request", "csr", csr.Name, "requester", csr.Spec.Username, "reason", checkErr.Error())
		if err := r.setCondition(ctx, csr, certificatesv1.CertificateDenied, "Renewal denied: "+checkErr.Error()); err != nil {
			return err
		}
		uid := csr.UID
		return client.IgnoreNotFound(r.Delete(ctx, csr, client.Preconditions{UID: &uid}))
	}
	csrApproverDecisions.WithLabelValues(enrollment.CSRRenewal.String(), "approved").Inc()
	r.event(sw, corev1.EventTypeNormal, "RenewalApproved", "Approved certificate renewal %s for %s", csr.Name, csr.Spec.Username)
	log.Info("Approving renewal request", "csr", csr.Name, "requester", csr.Spec.Username)
	return r.setCondition(ctx, csr, certificatesv1.CertificateApproved, "Renewal of "+csr.Spec.Username+" by the same identity")
}

// checkRenewalAccess checks that the identity still has access: the Switch
// object it was issued for still exists (same UID), is at that generation
// and enrolled, and the RoleBinding of this identity binds exactly it. It returns
// the reason to deny, or "".
func (r *CSRApproverReconciler) checkRenewalAccess(ctx context.Context, sw *api.Switch, id enrollment.SwitchIdentity) (string, error) {
	username := id.Username()
	switch {
	case sw == nil:
		return fmt.Sprintf("switch %q does not exist", id.Name), nil
	case !sw.DeletionTimestamp.IsZero():
		return fmt.Sprintf("switch %q is being deleted", id.Name), nil
	case id.Tag != api.SwitchIdentityTag(sw.UID):
		return fmt.Sprintf("%s belongs to an earlier Switch object named %q, which was deleted", username, id.Name), nil
	case sw.Spec.ProvisioningGeneration != id.Generation:
		return fmt.Sprintf("%s belongs to provisioning generation %d; the switch is at %d", username, id.Generation, sw.Spec.ProvisioningGeneration), nil
	case !switchEnrolled(sw) || !id.Of(sw, sw.Spec.ProvisioningGeneration):
		return fmt.Sprintf("switch %q is not enrolled at provisioning generation %d", id.Name, id.Generation), nil
	}
	// The RoleBinding of the identity; until the switch access controller
	// moved a switch to the per-identity names after an upgrade, the one an
	// earlier release named after the switch.
	for _, name := range []string{SwitchRoleName(username), legacyAccessName(id.Name, true)} {
		binding := &rbacv1.RoleBinding{}
		err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: r.Access.namespace(), Name: name}, binding)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		if ownedBy(binding, id.Name, string(sw.UID)) && binding.DeletionTimestamp.IsZero() && len(binding.Subjects) == 1 &&
			binding.Subjects[0].Kind == rbacv1.UserKind && binding.Subjects[0].Name == username {
			return "", nil
		}
	}
	return fmt.Sprintf("no RoleBinding of switch %q binds %s; its access was revoked", id.Name, username), nil
}

func (r *CSRApproverReconciler) setCondition(ctx context.Context, csr *certificatesv1.CertificateSigningRequest, t certificatesv1.RequestConditionType, msg string) error {
	reason := csrReasonApproved
	if t == certificatesv1.CertificateDenied {
		reason = csrReasonDenied
	}
	csr = csr.DeepCopy()
	csr.Status.Conditions = append(csr.Status.Conditions, certificatesv1.CertificateSigningRequestCondition{
		Type: t, Status: corev1.ConditionTrue, Reason: reason, Message: msg, LastUpdateTime: metav1.Now(),
	})
	return r.SubResource("approval").Update(ctx, csr)
}

// SetupWithManager sets up the controller with the Manager.
func (r *CSRApproverReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Access == nil {
		return fmt.Errorf("the CSR approver needs the switch access reconciler")
	}
	if r.EnrollmentRequester == "" {
		return fmt.Errorf("the CSR approver needs the provisioning server's user name")
	}
	if r.deleted == nil {
		r.deleted = newDeletedEnrollments()
	}
	signer := predicate.NewPredicateFuncs(func(o client.Object) bool {
		csr, ok := o.(*certificatesv1.CertificateSigningRequest)
		return ok && (csr.Spec.SignerName == certificatesv1.KubeAPIServerClientSignerName || enrollment.IsRenewalCSRName(csr.Name))
	})
	return ctrl.NewControllerManagedBy(mgr).
		For(&certificatesv1.CertificateSigningRequest{}, builder.WithPredicates(signer, r.recordDeletion())).
		// A pending request must be checked again when its Switch changes:
		// a bumped generation, a reopened window or a deletion denies it at
		// once, before an operator could approve it (spec.enrollment.approval:
		// Manual) for an identity that is no longer current.
		Watches(&api.Switch{}, handler.EnqueueRequestsFromMapFunc(r.pendingEnrollmentsOf),
			builder.WithPredicates(predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{}))).
		Named("csrapprover").
		Complete(r)
}

// pendingEnrollmentsOf returns the pending enrollment requests of a Switch.
func (r *CSRApproverReconciler) pendingEnrollmentsOf(ctx context.Context, obj client.Object) []reconcile.Request {
	csrs := &certificatesv1.CertificateSigningRequestList{}
	if err := r.List(ctx, csrs, client.MatchingLabels{enrollment.CSRLabelEnrollment: "true"}); err != nil {
		logf.FromContext(ctx).Error(err, "listing enrollment requests of a changed Switch", "switch", obj.GetName())
		return nil
	}
	var out []reconcile.Request
	for i := range csrs.Items {
		csr := &csrs.Items[i]
		if csr.Annotations[enrollment.CSRAnnotationSwitch] != obj.GetName() ||
			enrollment.IsApproved(csr) || enrollment.IsDenied(csr) || enrollment.IsFailed(csr) {
			continue
		}
		out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(csr)})
	}
	return out
}
