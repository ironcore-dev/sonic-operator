// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

const (
	windowReasonOpened          = "Opened"
	windowReasonExpired         = "Expired"
	windowReasonMissingIdentity = enrollment.ReasonMissingIdentity
	conflictReasonNewWindow     = "NewWindow"

	// windowClockSkew is how far in the future a recorded window may have
	// opened. The manager's replicas record windows with their own clocks;
	// a leader that took over from one whose clock ran ahead must not take
	// the window that one opened a moment ago for a forgery.
	windowClockSkew = time.Minute
)

// EnrollmentReconciler opens a provisioning window whenever a Switch's
// spec.provisioningGeneration or spec.enrollment.reopenWindow changes, and
// closes it after Window. Opening a window invalidates every join token of
// earlier windows. Join tokens themselves are issued by the provisioning
// server when the switch fetches its ZTP script. The reconciler writes no
// device configuration and never approves certificates.
type EnrollmentReconciler struct {
	client.Client
	// APIReader reads join token Secrets uncached.
	APIReader client.Reader
	// Namespace holds the join token Secrets. Defaults to enrollment.DefaultNamespace.
	Namespace string
	// Window is how long a provisioning window stays open. Defaults to
	// enrollment.DefaultWindow.
	Window time.Duration
	// Recorder emits events on Switches. Optional.
	Recorder events.EventRecorder
	// Now overrides the clock in tests.
	Now func() time.Time
}

// Join token Secrets of earlier windows are deleted in their namespace only,
// by the Role in config/enrollment.
// The window annotation is written with patch on switches.
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches,verbs=get;list;watch;patch
// +kubebuilder:rbac:groups=sonic.k8c.io,resources=switches/status,verbs=get;update;patch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch

func (r *EnrollmentReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *EnrollmentReconciler) namespace() string {
	if r.Namespace == "" {
		return enrollment.DefaultNamespace
	}
	return r.Namespace
}

func (r *EnrollmentReconciler) window() time.Duration {
	if r.Window <= 0 {
		return enrollment.DefaultWindow
	}
	return r.Window
}

func (r *EnrollmentReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *EnrollmentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// Uncached: the controller also reconciles on its own annotation and
	// status writes, and a cached read that has seen only the first of them
	// would look like a status that needs restoring.
	sw := &api.Switch{}
	if err := r.reader().Get(ctx, req.NamespacedName, sw); err != nil {
		// The join token Secret is garbage collected with the Switch.
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !sw.DeletionTimestamp.IsZero() || sw.Spec.ProvisioningGeneration <= 0 {
		return ctrl.Result{}, nil
	}
	now := r.now()

	// The window annotation, not status, says whether a window was opened
	// for the current spec: a status wipe, a restore without status, or a
	// writer of switches/status must neither reopen nor extend a window.
	rec, recorded := enrollment.RecordedWindow(sw)
	if !recorded || !rec.ForSpec(sw) {
		var annotated *enrollment.WindowRecord
		if recorded {
			annotated = &rec
		}
		adopted, found, err := r.unrecordedWindow(ctx, sw, annotated, now)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !found {
			return r.openWindow(ctx, sw, now)
		}
		if err := r.recordWindow(ctx, sw, adopted); err != nil {
			return ctrl.Result{}, err
		}
		rec = adopted
	} else if bounded, changed := r.boundedWindow(ctx, sw, rec, "the window annotation", now); changed {
		// The annotation is metadata: anyone who can write the Switch can
		// write it, and could record a window of any length or one that
		// opens later. It gets the bounds of a window opened now.
		if err := r.recordWindow(ctx, sw, bounded); err != nil {
			return ctrl.Result{}, err
		}
		rec = bounded
	}

	var restored *api.SwitchEnrollmentStatus
	if !rec.Reported(sw.Status.Enrollment) {
		// Status was wiped, restored from elsewhere or written by someone
		// else: report the recorded window again, never a new one.
		restored = rec.Status()
		if old := sw.Status.Enrollment; old != nil && old.ProvisioningGeneration == rec.ProvisioningGeneration && old.ReopenWindow == rec.ReopenWindow &&
			old.WindowOpenedAt != nil && old.WindowOpenedAt.Unix() == rec.OpenedAt.Unix() {
			restored.TokenIssuedAt, restored.RedeemedAt, restored.CertificateSigningRequest = old.TokenIssuedAt, old.RedeemedAt, old.CertificateSigningRequest
		}
		logf.FromContext(ctx).Info("Switch status does not report its recorded provisioning window; restoring it", "provisioningGeneration", rec.ProvisioningGeneration, "expires", rec.ExpiresAt)
		if r.Recorder != nil {
			r.Recorder.Eventf(sw, nil, corev1.EventTypeWarning, "ProvisioningWindowRestored", "RestoreProvisioningWindow",
				"status.enrollment did not report the provisioning window opened at %s; restored it. A status wipe or write never opens or extends a window",
				rec.OpenedAt.Format(time.RFC3339))
		}
	}

	expires := rec.ExpiresAt
	cond := metav1.Condition{
		Type: api.SwitchConditionProvisioningWindowOpen, Status: metav1.ConditionTrue, Reason: windowReasonOpened,
		ObservedGeneration: sw.Generation,
		Message:            fmt.Sprintf("Provisioning generation %d can enroll until %s", sw.Spec.ProvisioningGeneration, expires.UTC().Format(time.RFC3339)),
	}
	result := ctrl.Result{RequeueAfter: expires.Sub(now) + time.Second}
	if !now.Before(expires) {
		cond.Status, cond.Reason, result = metav1.ConditionFalse, windowReasonExpired, ctrl.Result{}
		cond.Message = fmt.Sprintf("The provisioning window closed at %s. Set spec.enrollment.reopenWindow to a new value to re-enroll with the same identity, or bump spec.provisioningGeneration to replace it", expires.UTC().Format(time.RFC3339))
	}
	if err := r.setConditions(ctx, sw, restored, cond); err != nil {
		return ctrl.Result{}, err
	}
	// On every reconcile, not only when a window opens: a delete that failed
	// once (a Conflict with the provisioning server's write) is retried, and
	// a join token Secret written for an earlier window from a stale read is
	// removed. A Secret the manager did not create is reported only when a
	// window opens.
	if err := r.deleteStaleToken(ctx, sw, restored != nil); err != nil {
		return ctrl.Result{}, err
	}
	return result, nil
}

// unrecordedWindow looks for a window opened for the current spec that the
// window annotation does not record: the annotation was lost (kubectl
// replace, a GitOps apply, a restore) or the window was opened by a version
// that kept it in status only. found is false if there is none, and a new
// window is opened.
//
// The evidence, strongest first:
//   - The Switch's join token Secret, issued in a window for the current
//     spec. Only the manager writes it, so a spent window stays spent
//     whatever status says. When the annotation records a window for
//     another spec, the Secret counts only if its window opened after the
//     recorded one: the spec was changed after the recorded window opened,
//     and that change opens a new window. A Secret of an earlier window is
//     one whose delete failed or that a write from a stale read left
//     behind, never evidence for the current spec.
//   - Without an annotation at all, status alone, as written before the
//     annotation existed. This keeps an enrollment that is in progress
//     across the upgrade going. Anyone who can write switches/status can
//     write it, so it gains nothing over a window opened now
//     (boundedWindow): a window that opens later than now is refused and
//     recorded as closed, and an adopted one ends no later than its own
//     expiry and its opening plus the window length. A window the
//     annotation records gets the same bounds.
//
// annotated is the window the annotation records for another spec, or nil.
func (r *EnrollmentReconciler) unrecordedWindow(ctx context.Context, sw *api.Switch, annotated *enrollment.WindowRecord, now time.Time) (rec enrollment.WindowRecord, found bool, err error) {
	source := ""
	secret := &corev1.Secret{}
	err = r.reader().Get(ctx, client.ObjectKey{Namespace: r.namespace(), Name: sw.Name}, secret)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return rec, false, err
	case enrollment.IsTokenSecret(secret, sw):
		if w, ok := enrollment.TokenSecretWindowRecord(secret); ok && w.ForSpec(sw) && (annotated == nil || w.OpenedAt.After(annotated.OpenedAt)) {
			rec, source = w, "the join token Secret"
		}
	}
	_, hasAnnotation := sw.Annotations[enrollment.WindowAnnotation]
	if source == "" && !hasAnnotation && legacyWindowCurrent(sw) {
		st := sw.Status.Enrollment
		rec = enrollment.WindowRecord{
			ProvisioningGeneration: st.ProvisioningGeneration, ReopenWindow: st.ReopenWindow,
			OpenedAt: st.WindowOpenedAt.UTC(), ExpiresAt: st.WindowExpiresAt.UTC(),
		}
		source = "status.enrollment"
	}
	if source == "" {
		return rec, false, nil
	}
	// Status never extends what the token Secret recorded.
	if st := sw.Status.Enrollment; st != nil && st.WindowOpenedAt != nil && st.WindowExpiresAt != nil &&
		st.WindowOpenedAt.Unix() == rec.OpenedAt.Unix() && st.WindowExpiresAt.Before(&metav1.Time{Time: rec.ExpiresAt}) {
		rec.ExpiresAt = st.WindowExpiresAt.UTC()
	}

	rec, _ = r.boundedWindow(ctx, sw, rec, source, now)
	logf.FromContext(ctx).Info("Recording a provisioning window the window annotation did not record",
		"source", source, "openedAt", rec.OpenedAt, "expiresAt", rec.ExpiresAt)
	return rec, true, nil
}

// boundedWindow applies the bounds of a window opened now to a window read
// from a source anyone with the right write access could have written: it
// opens no later than now (give or take windowClockSkew), and it ends no
// later than its opening plus the window length. A window that opens later
// is refused, and recorded as closed; no version of the controller opens a
// window in the future. changed reports whether the result differs from
// rec.
func (r *EnrollmentReconciler) boundedWindow(ctx context.Context, sw *api.Switch, rec enrollment.WindowRecord, source string, now time.Time) (bounded enrollment.WindowRecord, changed bool) {
	if rec.OpenedAt.After(now.Add(windowClockSkew)) {
		logf.FromContext(ctx).Info("Refusing a provisioning window that opens in the future; recording it as closed",
			"source", source, "openedAt", rec.OpenedAt, "expiresAt", rec.ExpiresAt)
		if r.Recorder != nil {
			// The skew is in the event: a window another replica opened a
			// moment ago is refused like this if this replica's clock is
			// behind by more than windowClockSkew (no NTP).
			r.Recorder.Eventf(sw, nil, corev1.EventTypeWarning, "ProvisioningWindowRefused", "RecordProvisioningWindow",
				"Refused the provisioning window that %s reports opened at %s, %s ahead of this manager's clock (%s), more than the tolerated clock skew of %s; it is recorded as closed. If the window was opened just now, the manager replicas' clocks disagree: synchronise them (NTP). Set spec.enrollment.reopenWindow to a new value to open a window",
				source, rec.OpenedAt.Format(time.RFC3339), rec.OpenedAt.Sub(now).Round(time.Second), now.UTC().Format(time.RFC3339), windowClockSkew)
		}
		return enrollment.NewWindowRecord(sw, now, 0), true
	}
	limit := rec.OpenedAt.Add(r.window())
	if !rec.ExpiresAt.After(limit) {
		return rec, false
	}
	logf.FromContext(ctx).Info("Shortening a provisioning window that lasts longer than --provisioning-window",
		"source", source, "openedAt", rec.OpenedAt, "expiresAt", rec.ExpiresAt, "limit", limit)
	if r.Recorder != nil {
		r.Recorder.Eventf(sw, nil, corev1.EventTypeWarning, "ProvisioningWindowShortened", "RecordProvisioningWindow",
			"The provisioning window that %s reports opened at %s and ends at %s, later than its opening plus the window length; it ends at %s",
			source, rec.OpenedAt.Format(time.RFC3339), rec.ExpiresAt.Format(time.RFC3339), limit.Format(time.RFC3339))
	}
	rec.ExpiresAt = limit
	return rec, true
}

// legacyWindowCurrent reports whether status alone describes a window for
// the current spec, as written before the window annotation existed.
func legacyWindowCurrent(sw *api.Switch) bool {
	st := sw.Status.Enrollment
	return st != nil && st.ProvisioningGeneration == sw.Spec.ProvisioningGeneration && st.ReopenWindow == enrollment.ReopenWindow(sw) &&
		st.WindowOpenedAt != nil && st.WindowExpiresAt != nil
}

// recordWindow writes the window annotation, conditional on the version read.
func (r *EnrollmentReconciler) recordWindow(ctx context.Context, sw *api.Switch, rec enrollment.WindowRecord) error {
	original := sw.DeepCopy()
	rec.Annotate(sw)
	return r.Patch(ctx, sw, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
}

func (r *EnrollmentReconciler) openWindow(ctx context.Context, sw *api.Switch, now time.Time) (ctrl.Result, error) {
	log := logf.FromContext(ctx)
	if sw.Spec.SerialNumber == "" || sw.Spec.MacAddress == "" {
		return ctrl.Result{}, r.setConditions(ctx, sw, nil, metav1.Condition{
			Type: api.SwitchConditionProvisioningWindowOpen, Status: metav1.ConditionFalse, Reason: windowReasonMissingIdentity,
			ObservedGeneration: sw.Generation,
			Message:            "Enrollment binds the join token to the switch's serial number and MAC address; set spec.serialNumber and spec.macAddress",
		})
	}
	if _, err := enrollment.NormalizeMAC(sw.Spec.MacAddress); err != nil {
		return ctrl.Result{}, r.setConditions(ctx, sw, nil, metav1.Condition{
			Type: api.SwitchConditionProvisioningWindowOpen, Status: metav1.ConditionFalse, Reason: windowReasonMissingIdentity,
			ObservedGeneration: sw.Generation,
			Message:            fmt.Sprintf("spec.macAddress is not a MAC address: %v", err),
		})
	}

	// The annotation first: once it is written, a failed status write is
	// completed from it and never opens a second window.
	rec := enrollment.NewWindowRecord(sw, now, r.window())
	if err := r.recordWindow(ctx, sw, rec); err != nil {
		return ctrl.Result{}, err
	}
	expires := rec.ExpiresAt
	err := r.setConditions(ctx, sw, rec.Status(),
		metav1.Condition{
			Type: api.SwitchConditionProvisioningWindowOpen, Status: metav1.ConditionTrue, Reason: windowReasonOpened,
			ObservedGeneration: sw.Generation,
			Message:            fmt.Sprintf("Provisioning generation %d can enroll until %s", sw.Spec.ProvisioningGeneration, expires.UTC().Format(time.RFC3339)),
		},
		metav1.Condition{
			Type: api.SwitchConditionEnrollmentConflict, Status: metav1.ConditionFalse, Reason: conflictReasonNewWindow,
			ObservedGeneration: sw.Generation,
			Message:            "No enrollment conflict in the current provisioning window",
		})
	if err != nil {
		return ctrl.Result{}, err
	}
	// Tokens of earlier windows are already useless because they are bound
	// to their window; deleting them removes even their hashes.
	if err := r.deleteStaleToken(ctx, sw, true); err != nil {
		return ctrl.Result{}, err
	}
	log.Info("Opened provisioning window", "provisioningGeneration", sw.Spec.ProvisioningGeneration, "expires", expires)
	if r.Recorder != nil {
		r.Recorder.Eventf(sw, nil, corev1.EventTypeNormal, "ProvisioningWindowOpened", "OpenProvisioningWindow",
			"Provisioning generation %d can fetch and redeem a join token until %s", sw.Spec.ProvisioningGeneration, expires.UTC().Format(time.RFC3339))
	}
	return ctrl.Result{RequeueAfter: r.window() + time.Second}, nil
}

// deleteStaleToken deletes the switch's join token Secret unless it was
// issued for the window status reports. reportForeign reports a Secret
// under the join token name that the manager did not create, and fails.
func (r *EnrollmentReconciler) deleteStaleToken(ctx context.Context, sw *api.Switch, reportForeign bool) error {
	secret := &corev1.Secret{}
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: r.namespace(), Name: sw.Name}, secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	switch {
	case enrollment.IsEarlierSwitchTokenSecret(secret, sw):
		// Left over from an earlier Switch of the same name, waiting for
		// garbage collection or orphaned. It is never reused; deleting it
		// lets the provisioning server issue this Switch's token.
	case !enrollment.IsTokenSecret(secret, sw):
		// Never delete a Secret this controller did not create.
		if !reportForeign {
			return nil
		}
		if r.Recorder != nil {
			r.Recorder.Eventf(sw, nil, corev1.EventTypeWarning, enrollment.ReasonTokenSecretConflict, "OpenProvisioningWindow",
				"Secret %s/%s exists but is not a join token Secret the manager created; the switch cannot enroll until it is removed", secret.Namespace, secret.Name)
		}
		return fmt.Errorf("secret %s/%s exists but is not a join token of switch %q", secret.Namespace, secret.Name, sw.Name)
	case enrollment.TokenSecretWindow(secret) == enrollment.WindowKey(sw):
		return nil
	}
	err := r.Delete(ctx, secret, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// setConditions sets the enrollment status (when st is not nil) and the
// given conditions, with an optimistic lock so that the provisioning
// server's concurrent writes are not lost.
func (r *EnrollmentReconciler) setConditions(ctx context.Context, sw *api.Switch, st *api.SwitchEnrollmentStatus, conds ...metav1.Condition) error {
	original := sw.DeepCopy()
	if st != nil {
		sw.Status.Enrollment = st
	}
	for _, c := range conds {
		meta.SetStatusCondition(&sw.Status.Conditions, c)
	}
	if equalStatus(original, sw) {
		return nil
	}
	return r.Status().Patch(ctx, sw, client.MergeFromWithOptions(original, client.MergeFromWithOptimisticLock{}))
}

func equalStatus(a, b *api.Switch) bool {
	pa, err := client.MergeFrom(a).Data(b)
	return err == nil && string(pa) == "{}"
}

// SetupWithManager sets up the controller with the Manager.
func (r *EnrollmentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&api.Switch{}, builder.WithPredicates(enrollmentPredicate())).
		Named("enrollment").
		Complete(r)
}

// enrollmentPredicate selects the Switch changes the enrollment controller
// acts on. Spec changes open windows; expiry is driven by RequeueAfter. A
// change of status.enrollment or of the window annotation is reconciled at
// once too, so that a status wipe or forge, or a dropped annotation, is
// restored promptly: until then /ztp answers 503, /enroll is refused, and a
// pending enrollment request reconciled meanwhile is denied. This does not
// loop: the controller's own writes trigger one more reconcile, which finds
// the status reporting the recorded window and writes nothing, and writes
// of conditions alone (window expiry) do not trigger.
func enrollmentPredicate() predicate.Predicate {
	return predicate.Or(predicate.GenerationChangedPredicate{}, predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			o, ok1 := e.ObjectOld.(*api.Switch)
			n, ok2 := e.ObjectNew.(*api.Switch)
			if !ok1 || !ok2 {
				return true
			}
			return o.Annotations[enrollment.WindowAnnotation] != n.Annotations[enrollment.WindowAnnotation] ||
				!equality.Semantic.DeepEqual(o.Status.Enrollment, n.Status.Enrollment)
		},
		CreateFunc:  func(event.CreateEvent) bool { return false },
		DeleteFunc:  func(event.DeleteEvent) bool { return false },
		GenericFunc: func(event.GenericEvent) bool { return false },
	})
}
