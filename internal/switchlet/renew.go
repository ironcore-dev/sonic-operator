// SPDX-License-Identifier: Apache-2.0

package switchlet

import (
	"context"
	"crypto"
	"errors"
	"fmt"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/utils/ptr"

	"github.com/kubermatic-labs/sonic-operator/internal/enrollment"
)

// RenewalCSRName is the fixed name of a switch's renewal
// CertificateSigningRequest, sonic-switch-renewal-<switch>. The switch reuses
// it for every renewal; the approver approves renewals only under it, and
// the per-switch ClusterRole the approver writes lets the switch get, watch
// and delete exactly this request (enrollment.RenewalCSRName).
func RenewalCSRName(switchName string) string {
	return enrollment.RenewalCSRName(switchName)
}

// ErrRenewalUnreadable means the switch may not read its renewal request
// back, so it cannot collect the certificate: its per-switch ClusterRole
// and ClusterRoleBinding, which the approver writes together with its Role
// and RoleBinding, are missing. Either its access was revoked, or the
// approver predates that grant. The switch keeps its current certificate
// and re-enrolls through a new provisioning window when it expires.
var ErrRenewalUnreadable = errors.New("the renewal CertificateSigningRequest cannot be read back with the switch's identity")

// errRenewalPending means the request is not issued yet.
var errRenewalPending = errors.New("renewal request is pending")

// renewer runs renewal attempts. It remembers the request it created, so
// that a request that disappears before it is issued (the approver denies
// and deletes a renewal it refuses) is reported instead of being created
// again at the polling interval.
type renewer struct {
	cs         kubernetes.Interface
	creds      *Credentials
	switchName string
	// created is the UID of the request this switchlet created and has not
	// collected yet.
	created types.UID
}

// renew runs one renewal attempt for username, the identity of the current
// certificate: it reads the switch's renewal request, removes one that is
// not this identity's pending request for the renewal key (left over from
// an earlier renewal, key or identity, or denied), creates the request if
// there is none, and returns the PEM certificate chain once it is issued.
func (r *renewer) renew(ctx context.Context, username string, lifetime time.Duration) ([]byte, error) {
	key, err := r.creds.RenewalKey()
	if err != nil {
		return nil, err
	}
	name := RenewalCSRName(r.switchName)
	csrs := r.cs.CertificatesV1().CertificateSigningRequests()
	current, err := csrs.Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsForbidden(err):
		// Checked before anything is created: a revoked switch keeps the
		// group-wide create, and its requests would only be denied.
		return nil, fmt.Errorf("%w (%s): %v", ErrRenewalUnreadable, name, err)
	case apierrors.IsNotFound(err):
		if r.created != "" {
			r.created = ""
			return nil, fmt.Errorf("renewal request %s disappeared before it was issued: the approver denies and deletes a renewal it refuses (see the Switch's events); requesting it again", name)
		}
		return nil, r.create(ctx, name, key, username, lifetime)
	case err != nil:
		return nil, fmt.Errorf("read renewal request %s: %w", name, err)
	}
	if stale := staleRenewal(current, key.Public(), username); stale != "" {
		// The switch may delete its own renewal request; the precondition
		// deletes exactly the request that was read.
		uid := current.UID
		if err := csrs.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("renewal request %s %s, and deleting it failed: %w", name, stale, err)
		}
		if current.UID == r.created {
			r.created = ""
			return nil, fmt.Errorf("renewal request %s %s; deleted it, the next attempt requests the renewal again", name, stale)
		}
		return nil, r.create(ctx, name, key, username, lifetime)
	}
	r.created = current.UID
	if len(current.Status.Certificate) == 0 {
		return nil, errRenewalPending
	}
	return current.Status.Certificate, nil
}

// The policy of Kubernetes' kube-apiserver-client signer
// (kube-controller-manager, pkg/controller/certificates/authority): it moves
// notBefore signerBackdate back, and for a requested lifetime shorter than
// signerShortLifetime leaves notAfter at the request's time plus that
// lifetime, so the issued certificate is signerBackdate longer than asked
// for. For longer lifetimes notAfter moves back with notBefore.
const (
	signerBackdate      = 5 * time.Minute
	signerShortLifetime = 8 * time.Hour
)

// RenewalLifetime is the lifetime a renewal asks for, given the lifetime
// observed on the current certificate (notAfter minus notBefore). A short
// certificate carries the signer's backdating on top of the lifetime that
// was asked for; asking for the observed lifetime would make every renewal
// signerBackdate longer (kubermatic-labs/sonic-operator#162), so it is taken
// off. The result is kept within what the approver approves.
func RenewalLifetime(observed time.Duration) time.Duration {
	lifetime := observed
	if lifetime-signerBackdate < signerShortLifetime {
		lifetime -= signerBackdate
	}
	switch {
	case observed <= 0 || lifetime > enrollment.CertificateLifetime:
		return enrollment.CertificateLifetime
	case lifetime < enrollment.MinCertificateLifetime:
		return enrollment.MinCertificateLifetime
	}
	return lifetime.Truncate(time.Second)
}

// create creates the renewal request and reports it pending. lifetime is the
// observed lifetime of the current certificate (see RenewalLifetime).
func (r *renewer) create(ctx context.Context, name string, key crypto.Signer, username string, lifetime time.Duration) error {
	csrPEM, err := CertificateRequest(key, username)
	if err != nil {
		return err
	}
	seconds := int32(RenewalLifetime(lifetime) / time.Second)
	req := &certificatesv1.CertificateSigningRequest{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: certificatesv1.CertificateSigningRequestSpec{
			Request:           csrPEM,
			SignerName:        certificatesv1.KubeAPIServerClientSignerName,
			ExpirationSeconds: ptr.To(seconds),
			Usages:            []certificatesv1.KeyUsage{certificatesv1.UsageDigitalSignature, certificatesv1.UsageClientAuth},
		},
	}
	created, err := r.cs.CertificatesV1().CertificateSigningRequests().Create(ctx, req, metav1.CreateOptions{})
	if err != nil {
		// AlreadyExists: someone else took the name in between; the next
		// attempt reads it.
		return fmt.Errorf("create renewal request %s: %w", name, err)
	}
	r.created = created.UID
	return errRenewalPending
}

// collected forgets the request whose certificate was installed and deletes
// it, so that the name is free for the next renewal. A failed delete is
// harmless: the next renewal removes the request as stale.
func (r *renewer) collected(ctx context.Context) {
	uid := r.created
	r.created = ""
	if uid == "" {
		return
	}
	_ = r.cs.CertificatesV1().CertificateSigningRequests().Delete(ctx, RenewalCSRName(r.switchName),
		metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
}

// staleRenewal returns why the request under the renewal name is not this
// identity's pending request for the renewal key, or "".
func staleRenewal(csr *certificatesv1.CertificateSigningRequest, pub crypto.PublicKey, username string) string {
	switch {
	case !csr.DeletionTimestamp.IsZero():
		return "is being deleted"
	case csr.Spec.Username != username:
		// kube-apiserver sets spec.username to the creator: an earlier
		// identity of this switch, or someone else.
		return fmt.Sprintf("was created by %q, not by %s", csr.Spec.Username, username)
	case !requestOf(csr.Spec.Request, pub, username):
		return "was created for another key or identity"
	case csr.Spec.SignerName != certificatesv1.KubeAPIServerClientSignerName:
		return "is for signer " + csr.Spec.SignerName
	}
	for _, c := range csr.Status.Conditions {
		if (c.Type == certificatesv1.CertificateDenied || c.Type == certificatesv1.CertificateFailed) && c.Status != corev1.ConditionFalse {
			return fmt.Sprintf("was %s (%s: %s)", c.Type, c.Reason, c.Message)
		}
	}
	return ""
}
