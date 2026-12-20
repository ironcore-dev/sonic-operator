// SPDX-License-Identifier: Apache-2.0

// Package enrollment implements the cluster side of switch enrollment: the
// provisioning window, single-use join tokens and the enrollment endpoint of
// the provisioning server, which turns a redeemed token into a Kubernetes
// CertificateSigningRequest. It can create CertificateSigningRequests but
// never approve them.
package enrollment

import (
	"encoding/json"
	"fmt"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	api "github.com/kubermatic-labs/sonic-operator/api/v1alpha1"
)

const (
	// DefaultNamespace holds the hashed join tokens, one Secret per switch
	// named after the switch. It is kept apart from sonic-switches, where
	// each switch will be able to read the Secret named after it.
	DefaultNamespace = "sonic-enrollment"

	// DefaultWindow is how long a provisioning window stays open.
	DefaultWindow = 30 * time.Minute

	// CertificateLifetime is the requested lifetime of enrollment certificates.
	CertificateLifetime = 30 * 24 * time.Hour
)

// ReopenWindow returns spec.enrollment.reopenWindow of a switch.
func ReopenWindow(sw *api.Switch) string {
	if sw.Spec.Enrollment == nil {
		return ""
	}
	return sw.Spec.Enrollment.ReopenWindow
}

// Approval returns the effective spec.enrollment.approval of a switch.
func Approval(sw *api.Switch) api.EnrollmentApproval {
	if sw.Spec.Enrollment == nil || sw.Spec.Enrollment.Approval == "" {
		return api.EnrollmentApprovalAutomatic
	}
	return sw.Spec.Enrollment.Approval
}

// WindowAnnotation records on the Switch object which provisioning window
// was opened for which spec. status.enrollment reports the window, but a
// status wipe, a restore without status or anyone who can write
// switches/status could otherwise reopen or extend a window without a spec
// change. The annotation is metadata, which the status subresource cannot
// change; whoever can change it can also open a window through
// spec.enrollment.reopenWindow.
const WindowAnnotation = "sonic.k8c.io/provisioning-window"

// WindowRecord is the content of WindowAnnotation.
type WindowRecord struct {
	ProvisioningGeneration int64     `json:"provisioningGeneration"`
	ReopenWindow           string    `json:"reopenWindow,omitempty"`
	OpenedAt               time.Time `json:"openedAt"`
	ExpiresAt              time.Time `json:"expiresAt"`
}

// NewWindowRecord returns the record of a window opened now for the
// switch's current spec. Times are kept in whole seconds, like metav1.Time.
func NewWindowRecord(sw *api.Switch, now time.Time, length time.Duration) WindowRecord {
	opened := now.UTC().Truncate(time.Second)
	return WindowRecord{
		ProvisioningGeneration: sw.Spec.ProvisioningGeneration, ReopenWindow: ReopenWindow(sw),
		OpenedAt: opened, ExpiresAt: opened.Add(length),
	}
}

// RecordedWindow returns the window recorded on the Switch, if any.
func RecordedWindow(sw *api.Switch) (WindowRecord, bool) {
	raw, ok := sw.Annotations[WindowAnnotation]
	if !ok {
		return WindowRecord{}, false
	}
	var w WindowRecord
	if err := json.Unmarshal([]byte(raw), &w); err != nil || w.ProvisioningGeneration <= 0 || w.OpenedAt.IsZero() || w.ExpiresAt.IsZero() {
		return WindowRecord{}, false
	}
	return w, true
}

// ForSpec reports whether the record is of a window opened for the switch's
// current provisioningGeneration and reopenWindow.
func (w WindowRecord) ForSpec(sw *api.Switch) bool {
	return w.ProvisioningGeneration == sw.Spec.ProvisioningGeneration && w.ReopenWindow == ReopenWindow(sw)
}

// Annotate writes the record into the Switch's annotations.
func (w WindowRecord) Annotate(sw *api.Switch) {
	raw, _ := json.Marshal(w)
	if sw.Annotations == nil {
		sw.Annotations = map[string]string{}
	}
	sw.Annotations[WindowAnnotation] = string(raw)
}

// Status returns the status.enrollment that reports the window.
func (w WindowRecord) Status() *api.SwitchEnrollmentStatus {
	return &api.SwitchEnrollmentStatus{
		ProvisioningGeneration: w.ProvisioningGeneration, ReopenWindow: w.ReopenWindow,
		WindowOpenedAt: &metav1.Time{Time: w.OpenedAt}, WindowExpiresAt: &metav1.Time{Time: w.ExpiresAt},
	}
}

// Reported reports whether status.enrollment describes exactly this window.
func (w WindowRecord) Reported(st *api.SwitchEnrollmentStatus) bool {
	return st != nil && st.ProvisioningGeneration == w.ProvisioningGeneration && st.ReopenWindow == w.ReopenWindow &&
		st.WindowOpenedAt != nil && st.WindowOpenedAt.Unix() == w.OpenedAt.Unix() &&
		st.WindowExpiresAt != nil && st.WindowExpiresAt.Unix() == w.ExpiresAt.Unix()
}

// WindowCurrent reports whether a window was opened for the switch's current
// provisioningGeneration and reopenWindow value: the WindowAnnotation
// records it, and status.enrollment reports exactly that window. A status
// that disagrees with the record (wiped, restored or written by someone
// else) is no window; the enrollment controller restores it from the record.
func WindowCurrent(sw *api.Switch) bool {
	w, ok := RecordedWindow(sw)
	return sw.Spec.ProvisioningGeneration > 0 && ok && w.ForSpec(sw) && w.Reported(sw.Status.Enrollment)
}

// WindowOpen reports whether the switch's current provisioning window is open at now.
func WindowOpen(sw *api.Switch, now time.Time) bool {
	return WindowCurrent(sw) && now.Before(sw.Status.Enrollment.WindowExpiresAt.Time)
}

// WindowKey identifies the current window of a switch. A join token is valid
// only in the window it was issued for.
func WindowKey(sw *api.Switch) string {
	st := sw.Status.Enrollment
	if st == nil || st.WindowOpenedAt == nil {
		return ""
	}
	return fmt.Sprintf("%d/%d/%s", st.ProvisioningGeneration, st.WindowOpenedAt.Unix(), st.ReopenWindow)
}
